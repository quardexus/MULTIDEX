// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/quardexus/multidex/internal/inference"
)

// Internal service sessions of Smart Memory and context-optimization workers,
// and of memory submission controllers, are written to disk only while the
// diagnostic debug port is open (Deps.PersistServiceSessions). Otherwise they
// live in memory, and their worker job and memory operation records carry what
// a restart keeps. Subagents and analysis jobs are persisted as before.
//
// No internal session is read at startup. The index below names every
// internal directory, so New leaves those directories unopened and lookup
// opens one when something asks for it. The index is a cache, not an
// authority: a directory it does not name is read at startup as before, and
// when that read finds an internal session the index learns it, so a lost or
// torn append only costs reads at the next startup. Only the one-time archive
// pass (internal_archive.go) moves directories; nothing here removes one.

const internalIndexFile = "internal-sessions.jsonl"

// internalIndexEntry names one internal session with the edges startup needs
// without its metadata: the owner whose deletion hides it, and its kind. An
// InMemory entry is a submission controller that was never written; lookup
// rebuilds it from its memory operation record. An Archived entry was moved
// to the archive folder: it is never opened, a worker reads as missing and a
// controller is rebuilt like one kept in memory.
type internalIndexEntry struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Parent    string `json:"parent"`
	Operation string `json:"memory_operation_id,omitempty"`
	InMemory  bool   `json:"in_memory,omitempty"`
	Archived  bool   `json:"archived,omitempty"`
}

func (entry internalIndexEntry) valid() bool {
	if !sessionName.MatchString(entry.ID) || !sessionName.MatchString(entry.Parent) || entry.ID == entry.Parent || entry.InMemory && entry.Archived {
		return false
	}
	switch entry.Kind {
	case "worker":
		return entry.Operation == "" && !entry.InMemory
	case "subagent":
		return entry.Operation == "" && !entry.InMemory && !entry.Archived
	case "memory_submission":
		return memoryOperationName.MatchString(entry.Operation)
	}
	return false
}

// rebuildable reports an entry lookup restores without its directory.
func (entry internalIndexEntry) rebuildable() bool {
	return entry.Kind == "memory_submission" && (entry.InMemory || entry.Archived)
}

func internalIndexEntryFor(meta sessionMeta, inMemory bool) internalIndexEntry {
	return internalIndexEntry{ID: meta.ID, Kind: meta.Internal.Kind, Parent: meta.Internal.ParentSessionID,
		Operation: meta.Internal.MemoryOperationID, InMemory: inMemory}
}

// serviceWorkerRequest reports a worker whose session the debug-port rule
// governs: Smart Memory record and recall, and context optimization.
func serviceWorkerRequest(request WorkerRequest) bool {
	return request.ToolScope == workerToolScopeNone &&
		(request.Purpose == memoryRecordPurpose || request.Purpose == memoryRecallPurpose || request.Purpose == contextOptimizationPurpose)
}

func errorCode(err error) string {
	var coded *Error
	if errors.As(err, &coded) {
		return coded.Code
	}
	return ""
}

// internalIndex is what one read of the index found. Damaged means the file
// exists but could not be used at all; startup then rewrites it whole.
type internalIndex struct {
	entries map[string]internalIndexEntry
	damaged bool
}

func (s *diskStore) internalIndexPath() string { return filepath.Join(s.root, internalIndexFile) }

func (s *diskStore) readInternalIndex() internalIndex {
	index := internalIndex{entries: map[string]internalIndexEntry{}}
	raw, err := readJSONBytes(s.internalIndexPath())
	if os.IsNotExist(err) {
		return index
	}
	if err != nil {
		detail, _ := clipUTF8(err.Error(), 1024)
		log.Printf("Internal session index is unavailable; startup reads every conversation once and rewrites it: %s", detail)
		index.damaged = true
		return index
	}
	// A torn or foreign line only loses its own entry. Later lines win.
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var entry internalIndexEntry
		if json.Unmarshal(line, &entry) == nil && entry.valid() {
			index.entries[entry.ID] = entry
		}
	}
	return index
}

func internalIndexLines(entries []internalIndexEntry) []byte {
	var out bytes.Buffer
	for _, entry := range entries {
		if raw, err := json.Marshal(entry); err == nil && entry.valid() {
			out.Write(raw)
			out.WriteByte('\n')
		}
	}
	return out.Bytes()
}

// appendInternalIndex adds entries. A lost line costs one read at the next
// startup, but the mark of an archived session must be on the disk before its
// folder moves. The leading newline ends a line torn by a crash.
func (s *diskStore) appendInternalIndex(entries ...internalIndexEntry) error {
	lines := internalIndexLines(entries)
	if len(lines) == 0 {
		return nil
	}
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	file, err := os.OpenFile(s.internalIndexPath(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	_, err = file.Write(append([]byte{'\n'}, lines...))
	if err == nil && slices.ContainsFunc(entries, func(entry internalIndexEntry) bool { return entry.Archived }) {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func (s *diskStore) rewriteInternalIndex(entries []internalIndexEntry) error {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	return s.write(s.internalIndexPath(), internalIndexLines(entries), maxFileBytes)
}

// indexInternal records a new internal session. A failure is logged, not
// returned: the session itself is unaffected and its directory, if any, is
// read once at the next startup instead.
func (s *diskStore) indexInternal(entry internalIndexEntry) {
	if err := s.appendInternalIndex(entry); err != nil {
		detail, _ := clipUTF8(err.Error(), 1024)
		log.Printf("Internal session index was not updated for %q; the next startup reads it once: %s", entry.ID, detail)
	}
}

// keptServiceSessions: a finished memory or optimization job is its record; only
// the latest conversations of such jobs stay to be looked at.
var keptServiceSessions = 32

func (s *Service) retireServiceSession(id string) {
	if !s.store.inMemory(id) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = append(s.retired, id)
	for len(s.retired) > keptServiceSessions {
		delete(s.sessions, s.retired[0])
		s.retired = slices.Delete(s.retired, 0, 1)
	}
}

func (s *diskStore) inMemory(id string) bool {
	_, ok := s.memoryOnly.Load(id)
	return ok
}

// inMemoryPath reports a path inside the directory of a session kept in
// memory. Writes there are skipped so that no such directory appears.
func (s *diskStore) inMemoryPath(path string) bool {
	relative, err := filepath.Rel(s.root, path)
	if err != nil {
		return false
	}
	first, _, _ := strings.Cut(filepath.ToSlash(relative), "/")
	return sessionName.MatchString(first) && s.inMemory(first)
}

func (s *diskStore) persistingServiceSessions() bool {
	return s.persistServiceSessions == nil || s.persistServiceSessions()
}

// createInternal is the entry point of hosts that do not know the worker
// purpose: memory submission controllers follow the debug-port rule here.
func (s *diskStore) createInternal(meta sessionMeta) error {
	inMemory := meta.Internal != nil && meta.Internal.Kind == "memory_submission" && !s.persistingServiceSessions()
	return s.createInternalSession(meta, inMemory)
}

// createInternalSession writes an internal session, or with inMemory only
// registers it so that nothing under its directory is ever written. The index
// line goes first: a written directory is unindexed only if that append
// failed, and the next startup then reads it once and indexes it.
func (s *diskStore) createInternalSession(meta sessionMeta, inMemory bool) error {
	if !sessionName.MatchString(meta.ID) || !validSessionMeta(meta) || meta.Internal == nil {
		return fmt.Errorf("invalid internal conversation metadata")
	}
	if inMemory {
		s.memoryOnly.Store(meta.ID, struct{}{})
		// A controller owns a worker journal. Its line lets a restart rebuild it
		// from its memory operation instead of treating that journal as orphaned.
		if meta.Internal.Kind == "memory_submission" {
			s.indexInternal(internalIndexEntryFor(meta, true))
		}
		return nil
	}
	s.indexInternal(internalIndexEntryFor(meta, false))
	dir := filepath.Join(s.root, meta.ID)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	return s.commit(filepath.Join(dir, "session.json"), meta)
}

// readSessionMeta counts every session.json opened, so tests can bound what
// startup and lazy opening read. Every reader gets the current root of a
// flow-pinned conversation, never its saved system text (withCurrentRoot).
func (s *diskStore) readSessionMeta(id string, meta *sessionMeta) error {
	s.metaReads.Add(1)
	err := readJSON(filepath.Join(s.root, id, "session.json"), meta)
	if err == nil && meta.Internal != nil {
		s.internalMetaReads.Add(1)
	}
	if err == nil {
		withCurrentRoot(meta)
	}
	return err
}

// PersistsServiceSessions reports whether an internal service session created
// now is written to disk: only while the host's debug port is open.
func (s *Service) PersistsServiceSessions() bool {
	return s.deps.PersistServiceSessions == nil || s.deps.PersistServiceSessions()
}

// peek returns a conversation already open in this process. It never reads,
// so it is safe under worker and conversation locks.
func (s *Service) peek(id string) *conversation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessions[id]
}

// internalUnopened reports an indexed internal session that is not open yet.
func (s *Service) internalUnopened(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.unreadInternal[id]
	return ok
}

// openInternal opens an indexed internal session on first use. One reader
// per session; a failure is kept like the startup placeholder of an
// unreadable directory, until the next startup.
func (s *Service) openInternal(id string) (*conversation, error) {
	notFound := &Error{Code: "not_found", Detail: "conversation not found"}
	s.mu.RLock()
	_, known := s.unreadInternal[id]
	s.mu.RUnlock()
	if !known {
		return nil, notFound
	}
	for {
		s.mu.Lock()
		if conv := s.sessions[id]; conv != nil {
			s.mu.Unlock()
			return conv, nil
		}
		entry, known := s.unreadInternal[id]
		// An archived worker answers like a child that was never written: its
		// job record is the result.
		if !known || s.deleted[id] || entry.Archived && !entry.rebuildable() {
			s.mu.Unlock()
			return nil, notFound
		}
		if detail := s.internalOpenErrors[id]; detail != "" {
			s.mu.Unlock()
			return nil, &Error{Code: "storage", Detail: detail}
		}
		if wait := s.internalOpening[id]; wait != nil {
			s.mu.Unlock()
			<-wait
			continue
		}
		done := make(chan struct{})
		s.internalOpening[id] = done
		s.mu.Unlock()
		conv, err := s.readInternal(entry)
		s.mu.Lock()
		delete(s.internalOpening, id)
		close(done)
		if s.deleted[id] {
			s.mu.Unlock()
			return nil, notFound
		}
		if err != nil {
			detail, _ := clipUTF8("internal conversation is unavailable: "+err.Error(), 1024)
			s.internalOpenErrors[id] = detail
			s.mu.Unlock()
			return nil, &Error{Code: "storage", Detail: detail}
		}
		s.sessions[id] = conv
		delete(s.unreadInternal, id)
		// The archive pass moves only sessions no one opened in this process.
		s.openedInternal[id] = entry
		s.mu.Unlock()
		return conv, nil
	}
}

func (s *Service) readInternal(entry internalIndexEntry) (*conversation, error) {
	if entry.rebuildable() {
		return s.rebuildSubmissionController(entry)
	}
	var meta sessionMeta
	if err := s.store.readSessionMeta(entry.ID, &meta); err != nil {
		return nil, err
	}
	if meta.ID != entry.ID || !validSessionMeta(meta) || meta.Internal == nil || meta.Internal.Kind != entry.Kind ||
		meta.Internal.ParentSessionID != entry.Parent || meta.Internal.MemoryOperationID != entry.Operation {
		return nil, fmt.Errorf("conversation metadata differs from its internal index entry")
	}
	// Startup marks the checkpoints of unloaded sessions for proof on first use.
	return &conversation{meta: meta, checkpointRecoveryPending: !systemWorker(meta)}, nil
}

// rebuildSubmissionController restores a controller kept in memory, or one
// whose directory was archived, from its memory operation record, exactly as
// StartMemorySubmission created it. The controller owns no transcript beyond
// that one durable system turn, so nothing of it is ever written again.
func (s *Service) rebuildSubmissionController(entry internalIndexEntry) (*conversation, error) {
	conv, err := s.submissionControllerFromOperation(entry)
	if err != nil {
		return nil, err
	}
	s.store.memoryOnly.Store(entry.ID, struct{}{})
	return conv, nil
}

func (s *Service) submissionControllerFromOperation(entry internalIndexEntry) (*conversation, error) {
	var record memoryOperationRecord
	if err := s.memory.disk.readJSON(filepath.Join(s.memory.disk.root, "operations", entry.Operation+".json"), &record); err != nil {
		return nil, fmt.Errorf("memory submission journal is unavailable: %w", err)
	}
	record.Request.Kind, record.Request.Trigger = record.View.Kind, record.View.Trigger
	if err := validateMemoryOperation(record, entry.Operation); err != nil {
		return nil, err
	}
	sub := record.Submission
	if sub == nil || sub.SessionID != entry.ID || record.View.SessionID != entry.Parent || record.View.Trigger != memoryOperationSubmission {
		return nil, fmt.Errorf("memory submission controller differs from its operation")
	}
	target, err := s.lookup(entry.Parent)
	if err != nil {
		return nil, err
	}
	owner := metaAgentOwner(target.meta)
	created := record.View.CreatedAt
	finished := created
	meta := sessionMeta{Schema: toolsSessionSchema, ID: entry.ID, Mode: memoryAutoToolsMode, System: memorySubmissionSystem, Owner: &owner, CreatedAt: created,
		Internal: &InternalSession{Kind: "memory_submission", MemoryOperationID: record.View.ID, ParentSessionID: record.View.SessionID, RequestID: record.View.RequestID}}
	if !validSessionMeta(meta) {
		return nil, fmt.Errorf("memory submission controller metadata is invalid")
	}
	turn := Turn{ID: sub.TurnID, Number: 1, RequestID: record.View.RequestID, Mode: memoryAutoToolsMode, Provider: record.View.Provider, Model: record.View.Model,
		Effort: sub.Effort, State: "completed", Revision: 1, RequestedProfile: inference.ProfileAgent, AcceptedAt: created, FinishedAt: &finished}
	return &conversation{meta: meta, loaded: true, turns: []Turn{turn}, revision: 1, durable: 1}, nil
}

// unopenedInternalChildren lists indexed internal sessions of parent that are
// not open yet, of the given kind or of any kind when kind is empty.
func (s *Service) unopenedInternalChildren(parent, kind string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for id, entry := range s.unreadInternal {
		if entry.Parent == parent && (kind == "" || entry.Kind == kind) {
			out = append(out, id)
		}
	}
	return out
}

// deletionTargetsWithUnopened is id with every internal descendant, open or
// only indexed. all is a snapshot of the open conversations.
func (s *Service) deletionTargetsWithUnopened(id string, all map[string]*conversation) map[string]bool {
	s.mu.RLock()
	parents := make(map[string]string, len(s.unreadInternal))
	for child, entry := range s.unreadInternal {
		parents[child] = entry.Parent
	}
	s.mu.RUnlock()
	targets := map[string]bool{id: true}
	for changed := true; changed; {
		changed = false
		for sessionID, conv := range all {
			conv.mu.Lock()
			owned := conv.meta.Internal != nil && targets[conv.meta.Internal.ParentSessionID]
			conv.mu.Unlock()
			if owned && !targets[sessionID] {
				targets[sessionID], changed = true, true
			}
		}
		for child, parent := range parents {
			if targets[parent] && !targets[child] {
				targets[child], changed = true, true
			}
		}
	}
	return targets
}

// memoryCompletionSink stands in for the call archive of a session kept in
// memory. It keeps the archive's ordering rules and stores nothing.
type memoryCompletionSink struct {
	mu      sync.Mutex
	prefix  ArchivePrefix
	attempt uint64
}

func newMemoryCompletionSink(session, call string) *memoryCompletionSink {
	return &memoryCompletionSink{prefix: ArchivePrefix{SessionID: session, CallID: call, Fields: map[string]int64{}, Source: "memory"}}
}

func (m *memoryCompletionSink) Append(field, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if field != "draft" && field != "reasoning" && field != "final" {
		return fmt.Errorf("unsupported stream field")
	}
	if _, ok := m.prefix.Fields[field]; field == "final" && ok {
		return fmt.Errorf("authoritative final is already recorded")
	}
	m.prefix.Fields[field] += int64(len(text))
	m.prefix.Bytes += int64(len(text))
	return nil
}

func (m *memoryCompletionSink) Dispatch(attempt uint64, transport string, data json.RawMessage, _ *inference.CallCapacity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if attempt != m.attempt+1 || transport == "" || !json.Valid(data) {
		return fmt.Errorf("invalid archive dispatch")
	}
	m.attempt = attempt
	return nil
}

func (m *memoryCompletionSink) Seal(terminal json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !json.Valid(terminal) {
		return fmt.Errorf("invalid archive terminal JSON")
	}
	m.prefix.Sealed = true
	return nil
}

func (m *memoryCompletionSink) Prefix() ArchivePrefix {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.prefix
	p.Fields = make(map[string]int64, len(m.prefix.Fields))
	for field, total := range m.prefix.Fields {
		p.Fields[field] = total
	}
	return p
}

func (m *memoryCompletionSink) Close() error { return nil }

// workerOutputDigest is the SHA-256 a job record keeps beside a complete
// output, so a record without its child session can prove that output.
func workerOutputDigest(result WorkerResult) string {
	if result.OutputTruncated || result.Output == "" {
		return ""
	}
	return hashString(result.Output)
}

// validateStandaloneWorkerRecord proves a job from its own record: the child
// session was kept in memory while the debug port was closed, was removed, or
// is a service worker's, whose record is the result. Unfinished jobs are
// settled by the restart that reads them.
func validateStandaloneWorkerRecord(record workerRecord) error {
	view := record.View
	if record.OutputSHA256 != "" && !view.Result.OutputTruncated && hashString(view.Result.Output) != record.OutputSHA256 {
		return fmt.Errorf("worker job result digest differs")
	}
	if (view.State == "completed" || view.State == "incomplete") && (!view.Result.Durable || view.Result.State != view.State || view.Child.TurnID == "") {
		return fmt.Errorf("worker job record has no durable result")
	}
	return nil
}

// internalSessionsAt sorts the startup listing: directories New reads, the
// indexed internal sessions it leaves unopened, and archived sessions whose
// move a crash interrupted (still in the conversation directory, never read).
// Used only by New.
func internalSessionsAt(names []string, index internalIndex, deleted map[string]bool) (read []string, unread map[string]internalIndexEntry, pending map[string]bool) {
	unread, pending = map[string]internalIndexEntry{}, map[string]bool{}
	present := make(map[string]bool, len(names))
	for _, name := range names {
		present[name] = true
		if deleted[name] {
			continue
		}
		if entry, ok := index.entries[name]; ok && !entry.InMemory {
			unread[name] = entry
			if entry.Archived {
				pending[name] = true
			}
			continue
		}
		read = append(read, name)
	}
	for id, entry := range index.entries {
		if (entry.InMemory || entry.Archived) && !present[id] && !deleted[id] {
			unread[id] = entry
		}
	}
	return read, unread, pending
}
