// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Legacy internal service sessions already on disk (Smart Memory record, recall
// and selector workers, context optimization workers and memory submission
// controllers) move once to a sibling archive folder,
// <conversations>-archive/internal/<id>, by a rename on the same volume. Subagents and analysis jobs stay. The host runs the pass in the
// background after its window or headless readiness and update acceptance.
//
// Each move first records the session as archived in the internal session
// index and then renames its directory, so a crash leaves it either in place
// or archived, never lost: an archived session is never opened again, and the
// next pass finishes a rename that did not happen. A moved worker reads like
// a child that was never written, so its job record is the result; a moved
// controller is rebuilt from its memory operation like one kept in memory.
// Deleted chats and their children are handled by session deletion cleanup,
// never this archive pass. Sessions created in this launch are not candidates.

const (
	internalArchiveStampFile = "internal-sessions-archive.json"
	internalArchiveSchema    = "mdx-agent-internal-archive/1"
)

// One pass moves at most internalArchiveBudget sessions, the next launch goes
// on, in batches that share one index append. Tests lower both and replace
// the rename to stop a pass the way a crash would.
var (
	internalArchiveBudget = 5000
	internalArchiveBatch  = 64
	internalArchiveRename = os.Rename
)

// InternalArchiveResult reports one pass of ArchiveInternalSessions.
type InternalArchiveResult struct {
	// Moved directories in this pass, including moves a crash interrupted.
	Moved int `json:"moved"`
	// Kept sessions stay where they are: subagents, analysis jobs, and sessions
	// whose job record or memory operation cannot prove them.
	Kept int `json:"kept"`
	// Deferred sessions are open, owned by unfinished work or could not be
	// renamed now; a later launch moves them.
	Deferred int `json:"deferred"`
	// Done means the pass is stamped and never runs again.
	Done bool `json:"done"`
}

type internalArchiveStamp struct {
	Schema     string    `json:"schema"`
	FinishedAt time.Time `json:"finished_at"`
	Moved      int       `json:"moved"`
}

// internalArchiveRoot is beside the conversation directory, on its volume.
func (s *diskStore) internalArchiveRoot() string {
	return filepath.Join(filepath.Dir(s.root), filepath.Base(s.root)+"-archive", "internal")
}

func (s *diskStore) internalArchiveStamped() bool {
	var stamp internalArchiveStamp
	return readJSON(filepath.Join(s.root, internalArchiveStampFile), &stamp) == nil && stamp.Schema == internalArchiveSchema
}

// prepareInternalArchive creates the archive folder and proves with an empty
// probe directory that a rename reaches it. Nothing is marked archived when a
// directory could only be copied there.
func (s *diskStore) prepareInternalArchive() error {
	root := s.internalArchiveRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	probe, err := os.MkdirTemp(s.root, ".archive-probe-")
	if err != nil {
		return err
	}
	moved := filepath.Join(root, filepath.Base(probe))
	if err := os.Rename(probe, moved); err != nil {
		_ = os.Remove(probe)
		return fmt.Errorf("the archive folder is not reachable by a rename: %w", err)
	}
	return os.Remove(moved)
}

// moveToArchive renames one session directory. A session already gone from
// the conversation directory is done; an archive entry of the same name is
// never overwritten.
func (s *diskStore) moveToArchive(id string) error {
	if !sessionName.MatchString(id) {
		return fmt.Errorf("invalid session identity")
	}
	source := filepath.Join(s.root, id)
	info, err := os.Lstat(source)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().Type() != os.ModeDir {
		return fmt.Errorf("conversation %s is not a plain directory", id)
	}
	target := filepath.Join(s.internalArchiveRoot(), id)
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("the archive already holds %s", id)
	} else if !os.IsNotExist(err) {
		return err
	}
	return internalArchiveRename(source, target)
}

// archivedInternalEntries learns archived sessions back from the archive
// folder. Only a damaged index needs this: one read per archived directory.
func (s *diskStore) archivedInternalEntries() []internalIndexEntry {
	root := s.internalArchiveRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []internalIndexEntry
	for _, entry := range entries {
		if !entry.IsDir() || !sessionName.MatchString(entry.Name()) {
			continue
		}
		var meta sessionMeta
		s.metaReads.Add(1)
		if readJSON(filepath.Join(root, entry.Name(), "session.json"), &meta) != nil || meta.ID != entry.Name() || !validSessionMeta(meta) || meta.Internal == nil {
			continue
		}
		s.internalMetaReads.Add(1)
		archived := internalIndexEntryFor(meta, false)
		archived.Archived = true
		if archived.valid() {
			out = append(out, archived)
		}
	}
	return out
}

// compactInternalIndex keeps one line per session once the pass is done.
// Appends wait on the same lock, so no line is lost.
func (s *diskStore) compactInternalIndex() error {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	index := s.readInternalIndex()
	if index.damaged {
		return nil
	}
	entries := make([]internalIndexEntry, 0, len(index.entries))
	for _, entry := range index.entries {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return s.write(s.internalIndexPath(), internalIndexLines(entries), maxFileBytes)
}

// archiveJournal is what the archive pass needs of one owner's worker journal.
type archiveJournal struct {
	children map[string]archiveJob
	// settled: every record readable and finished, and no active marker.
	settled bool
}

type archiveJob struct{ service, settled bool }

// readArchiveJournal reads the records of one owner without touching the
// runtime's lazily loaded journal state.
func (s *diskStore) readArchiveJournal(owner string) archiveJournal {
	journal := archiveJournal{children: map[string]archiveJob{}, settled: true}
	directory := filepath.Join(s.workerRoot(), owner)
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return journal
	}
	if err != nil {
		journal.settled = false
		return journal
	}
	active := map[string]bool{}
	var ids []string
	for _, entry := range entries {
		name := entry.Name()
		extension := filepath.Ext(name)
		id := strings.TrimSuffix(name, extension)
		if !workerJobName.MatchString(id) {
			continue
		}
		switch extension {
		case ".json":
			ids = append(ids, id)
		case workerActiveSuffix:
			active[id] = true
		}
	}
	for _, id := range ids {
		var record struct {
			Request struct {
				Purpose   string `json:"purpose"`
				ToolScope string `json:"tool_scope"`
			} `json:"request"`
			View struct {
				ID    string `json:"id"`
				State string `json:"state"`
				Child struct {
					SessionID string `json:"session_id"`
				} `json:"child"`
			} `json:"view"`
		}
		if readJSON(filepath.Join(directory, id+".json"), &record) != nil || record.View.ID != id {
			journal.settled = false
			continue
		}
		job := archiveJob{service: serviceWorkerRequest(WorkerRequest{ToolScope: record.Request.ToolScope, Purpose: record.Request.Purpose}),
			settled: workerTerminal(record.View.State) && !active[id]}
		journal.settled = journal.settled && job.settled
		if sessionName.MatchString(record.View.Child.SessionID) {
			journal.children[record.View.Child.SessionID] = job
		}
	}
	return journal
}

// waitCallArchiveMaintenance lets this launch's call-archive pass finish: it
// rewrites files inside the directories this pass moves.
func (s *Service) waitCallArchiveMaintenance(ctx context.Context) error {
	s.archive.mu.Lock()
	done := s.archive.maintenanceDone
	s.archive.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// controllerArchivable proves that a written controller is rebuilt exactly
// from its memory operation before its directory may leave.
func (s *Service) controllerArchivable(entry internalIndexEntry) error {
	var meta sessionMeta
	if err := s.store.readSessionMeta(entry.ID, &meta); err != nil {
		return err
	}
	rebuilt, err := s.submissionControllerFromOperation(entry)
	if err != nil {
		return err
	}
	if meta.ID != entry.ID || meta.Internal == nil || *meta.Internal != *rebuilt.meta.Internal || metaAgentOwner(meta) != metaAgentOwner(rebuilt.meta) ||
		meta.Schema != rebuilt.meta.Schema || meta.Mode != rebuilt.meta.Mode || meta.System != rebuilt.meta.System {
		return fmt.Errorf("written controller differs from the one its memory operation rebuilds")
	}
	return nil
}

// archiveCandidate is one session the pass may move. A deleted one belongs to
// a chat deleted before this launch: nothing can open it, so it needs neither
// a reservation nor an index line, and a crash leaves it to the next scan.
type archiveCandidate struct {
	entry   internalIndexEntry
	open    bool
	deleted bool
}

// planInternalArchive sorts the memory and optimization sessions into those
// to move now, those that stay and those a later launch moves. Candidates are
// the indexed sessions and the internal sessions of chats deleted before this
// launch, whose metadata startup never read. Sessions created in this
// process, including those written while the debug port is open, are never
// candidates.
func (s *Service) planInternalArchive(ctx context.Context) (eligible []archiveCandidate, kept, deferred int, err error) {
	var candidates []archiveCandidate
	movable := func(entry internalIndexEntry) bool {
		return !entry.InMemory && !entry.Archived && (entry.Kind == "worker" || entry.Kind == "memory_submission")
	}
	s.mu.RLock()
	for _, entry := range s.unreadInternal {
		if movable(entry) {
			candidates = append(candidates, archiveCandidate{entry: entry})
		} else if entry.Kind == "subagent" {
			kept++
		}
	}
	for id, entry := range s.openedInternal {
		if s.sessions[id] == nil || s.deleted[id] {
			continue
		}
		if movable(entry) {
			candidates = append(candidates, archiveCandidate{entry: entry, open: true})
		} else if entry.Kind == "subagent" {
			kept++
		}
	}
	s.mu.RUnlock()
	// Deleted owners are purged by deletion maintenance. Never move their
	// directories concurrently with the physical purge, including old markers.
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].entry.ID < candidates[j].entry.ID })
	journals := map[string]archiveJournal{}
	journal := func(owner string) archiveJournal {
		loaded, ok := journals[owner]
		if !ok {
			loaded = s.store.readArchiveJournal(owner)
			journals[owner] = loaded
		}
		return loaded
	}
	for _, item := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, kept, deferred, err
		}
		entry := item.entry
		switch entry.Kind {
		case "worker":
			job, found := journal(entry.Parent).children[entry.ID]
			if !found || !job.service {
				kept++
				continue
			}
			if !job.settled {
				deferred++
				continue
			}
		case "memory_submission":
			if !journal(entry.ID).settled {
				deferred++
				continue
			}
			if item.open {
				deferred++
				continue
			}
			// A deleted controller is never looked up again; a live one must be
			// rebuilt exactly once its directory left.
			if !item.deleted {
				if proofErr := s.controllerArchivable(entry); proofErr != nil {
					detail, _ := clipUTF8(proofErr.Error(), 1024)
					log.Printf("Internal session archive kept controller %q in place: %s", entry.ID, detail)
					kept++
					continue
				}
			}
		}
		if item.open {
			deferred++
			continue
		}
		eligible = append(eligible, item)
	}
	return eligible, kept, deferred, nil
}

// reserveInternalArchive marks unopened sessions archived in memory, so no
// lookup opens them from here on. It returns those it marked and how many
// were opened meanwhile.
func (s *Service) reserveInternalArchive(batch []internalIndexEntry) (reserved []internalIndexEntry, opened int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range batch {
		current, ok := s.unreadInternal[entry.ID]
		if !ok || s.sessions[entry.ID] != nil || s.internalOpening[entry.ID] != nil {
			if !s.deleted[entry.ID] {
				opened++
			}
			continue
		}
		if s.deleted[entry.ID] || current.Archived || current.InMemory {
			continue
		}
		current.Archived = true
		s.unreadInternal[entry.ID] = current
		reserved = append(reserved, current)
	}
	return reserved, opened
}

func (s *Service) releaseInternalArchive(reserved []internalIndexEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range reserved {
		if current, ok := s.unreadInternal[entry.ID]; ok {
			current.Archived = false
			s.unreadInternal[entry.ID] = current
		}
	}
}

// moveReserved renames reserved or interrupted moves. Callers hold the
// admission gate, so Close and DeleteSession wait for a batch instead of
// racing it. A failed rename stays archived and pending for a later launch.
func (s *Service) moveReserved(ids []string, result *InternalArchiveResult) {
	for _, id := range ids {
		if s.sessionDeleted(id) {
			continue
		}
		err := s.store.moveToArchive(id)
		s.mu.Lock()
		if err == nil {
			delete(s.archivePending, id)
		} else {
			s.archivePending[id] = true
		}
		s.mu.Unlock()
		if err != nil {
			result.Deferred++
			detail, _ := clipUTF8(err.Error(), 1024)
			log.Printf("Internal session archive left %q in place for a later launch: %s", id, detail)
			continue
		}
		result.Moved++
	}
}

// ArchiveInternalSessions runs the one-time archive pass, bounded per launch
// and cancellable; it returns at once after the pass was stamped. The host
// calls it from its startup data maintenance, never on the way to the window.
func (s *Service) ArchiveInternalSessions(ctx context.Context) (InternalArchiveResult, error) {
	s.archiveRunning.Lock()
	defer s.archiveRunning.Unlock()
	var result InternalArchiveResult
	if s.store.internalArchiveStamped() {
		result.Done = true
		return result, nil
	}
	if err := s.waitCallArchiveMaintenance(ctx); err != nil {
		return result, err
	}
	closed := &Error{Code: "closed", Detail: "conversation service is closed"}
	if s.isClosed() {
		return result, closed
	}
	if err := s.store.prepareInternalArchive(); err != nil {
		return result, err
	}
	// Moves a crash interrupted come first: their sessions are already
	// archived in the index and stay unopened.
	s.mu.RLock()
	pending := make([]string, 0, len(s.archivePending))
	for id := range s.archivePending {
		pending = append(pending, id)
	}
	s.mu.RUnlock()
	sort.Strings(pending)
	exhausted := false
	for start := 0; start < len(pending); start += internalArchiveBatch {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if result.Moved >= internalArchiveBudget {
			exhausted = true
			result.Deferred += len(pending) - start
			break
		}
		s.admissions.RLock()
		if s.isClosed() {
			s.admissions.RUnlock()
			return result, closed
		}
		s.moveReserved(pending[start:min(start+internalArchiveBatch, len(pending))], &result)
		s.admissions.RUnlock()
	}
	retry := result.Deferred
	result.Deferred = 0
	eligible, kept, deferred, err := s.planInternalArchive(ctx)
	result.Kept, result.Deferred = kept, deferred+retry
	if err != nil {
		return result, err
	}
	for start := 0; start < len(eligible); start += internalArchiveBatch {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if exhausted || result.Moved >= internalArchiveBudget {
			exhausted = true
			result.Deferred += len(eligible) - start
			break
		}
		s.admissions.RLock()
		if s.isClosed() {
			s.admissions.RUnlock()
			return result, closed
		}
		var live []internalIndexEntry
		var ids []string
		for _, item := range eligible[start:min(start+internalArchiveBatch, len(eligible))] {
			if item.deleted {
				ids = append(ids, item.entry.ID)
			} else {
				live = append(live, item.entry)
			}
		}
		reserved, opened := s.reserveInternalArchive(live)
		result.Deferred += opened
		if err := s.store.appendInternalIndex(reserved...); err != nil {
			s.releaseInternalArchive(reserved)
			s.admissions.RUnlock()
			return result, fmt.Errorf("record archived internal sessions: %w", err)
		}
		for _, entry := range reserved {
			ids = append(ids, entry.ID)
		}
		s.moveReserved(ids, &result)
		s.admissions.RUnlock()
	}
	if result.Moved > 0 || result.Deferred > 0 {
		log.Printf("Internal session archive moved %d sessions to %s; %d stay; %d wait for a later launch",
			result.Moved, s.store.internalArchiveRoot(), result.Kept, result.Deferred)
	}
	if exhausted || result.Deferred > 0 {
		return result, nil
	}
	if err := s.store.compactInternalIndex(); err != nil {
		detail, _ := clipUTF8(err.Error(), 1024)
		log.Printf("Internal session index was not compacted: %s", detail)
	}
	stamp := internalArchiveStamp{Schema: internalArchiveSchema, FinishedAt: time.Now().UTC(), Moved: result.Moved}
	if err := s.store.commit(filepath.Join(s.store.root, internalArchiveStampFile), stamp); err != nil {
		return result, fmt.Errorf("stamp the internal session archive: %w", err)
	}
	result.Done = true
	return result, nil
}
