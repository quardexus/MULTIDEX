// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/multidex/internal/securematerial"
)

// The intent precedes every removal. It contains identities, never arbitrary
// paths or message bodies. An interrupted purge can only repeat these removals.
// The tombstone and native ownership claims survive the content they protect.
type sessionPurgeRecord struct {
	Operations            []string              `json:"operations"`
	Complete              bool                  `json:"complete"`
	MemoryDialogs         []sessionMemoryDialog `json:"memory_dialogs"`
	DialogPrivacyComplete bool                  `json:"dialog_privacy_complete,omitempty"`
}

type sessionMemoryDialog struct {
	SessionID string     `json:"session_id"`
	Owner     AgentOwner `json:"owner"`
}

func deletionTurnUncertain(turn Turn) bool {
	if turn.State == "running" {
		return true
	}
	for _, step := range turn.Steps {
		unknown := step.State == "uncertain" || step.Receipt != nil && step.Receipt.MayHaveExecuted && !step.Receipt.OK
		if step.State == "dispatch_intent" || unknown && toolStepMayMutate(step) && !answeredCallError(step) {
			return true
		}
	}
	return false
}

// answeredCallError: the bus marks every dispatched call, even one its app answered with an error.
func answeredCallError(step ToolStep) bool {
	if step.Request == nil || step.Request.Name != "apps.call" || step.Receipt == nil || step.Receipt.Error == nil {
		return false
	}
	switch step.Receipt.Error.Code {
	case "tool_error", "result_too_large", "denied": // a module
		return true
	case "provider_error", "current_unavailable", "unknown_target", "invalid_arguments": // the platform's providers app
		return true
	}
	return false
}

// nativeCallEnded finds the turn behind a pending or suspect binding; without one it stays unresolved.
func nativeCallEnded(binding nativeBinding, turns []Turn) bool {
	for index := len(turns) - 1; index >= 0; index-- {
		turn := turns[index]
		if binding.State == nativeStatePending && turn.ID != binding.PendingTurnID ||
			nativeKindFor(turn.Provider) != binding.Kind && nativeKindFor(executionRoute(turn).Provider) != binding.Kind {
			continue
		}
		return turn.State != "running"
	}
	return false
}

func validSessionDeletion(record sessionDeletionRecord, id string) bool {
	if record.Schema != sessionDeletionSchema || record.SessionID != id || !validDeletedSessionID(id) || record.DeletedAt.IsZero() || len(record.Sessions) == 0 {
		return false
	}
	targets := map[string]bool{}
	for _, child := range record.Sessions {
		if (child != id && !sessionName.MatchString(child)) || targets[child] {
			return false
		}
		targets[child] = true
	}
	if !targets[id] {
		return false
	}
	if record.Purge != nil {
		dialogs := map[string]bool{}
		for _, scope := range record.Purge.MemoryDialogs {
			if !targets[scope.SessionID] || !sessionName.MatchString(scope.SessionID) || !validAgentOwner(scope.Owner) || dialogs[scope.SessionID] {
				return false
			}
			dialogs[scope.SessionID] = true
		}
		seen := map[string]bool{}
		for _, operation := range record.Purge.Operations {
			if !memoryOperationName.MatchString(operation) || seen[operation] {
				return false
			}
			seen[operation] = true
		}
	}
	for _, claim := range record.NativeClaims {
		if !targets[claim.SessionID] || claim.Version != "1.0" || !validAgentOwner(claim.Owner) || !canonicalNativeID(claim.Ref.ID) || !nativeImportedProvider("cli:"+string(claim.Ref.Kind)) {
			return false
		}
	}
	return true
}

func (s *diskStore) readSessionDeletion(id string) (sessionDeletionRecord, error) {
	var record sessionDeletionRecord
	if !validDeletedSessionID(id) {
		return record, fmt.Errorf("invalid deletion identity")
	}
	if err := ensureMemoryDirectory(s.deletionDirectory(), false); err != nil {
		return record, err
	}
	if err := readJSON(filepath.Join(s.deletionDirectory(), id+".json"), &record); err != nil {
		return record, err
	}
	if !validSessionDeletion(record, id) {
		return record, fmt.Errorf("invalid deletion record")
	}
	return record, nil
}

func (s *diskStore) sessionDeletionRecords() ([]sessionDeletionRecord, error) {
	if err := ensureMemoryDirectory(s.deletionDirectory(), false); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(s.deletionDirectory())
	if err != nil {
		return nil, err
	}
	records := []sessionDeletionRecord{}
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if entry.IsDir() || id == entry.Name() || !validDeletedSessionID(id) {
			continue
		}
		record, err := s.readSessionDeletion(id)
		if err != nil {
			return nil, fmt.Errorf("deletion %s: %w", id, err)
		}
		records = append(records, record)
	}
	return records, nil
}

// ensurePurgePath validates fixed path components under a directory handle.
// RemoveAll never follows links; rejecting reparse points also avoids treating
// a replaced session/worker/archive root as proof of ownership on Windows.
func ensurePurgePath(root *os.Root, relative string) error {
	if !filepath.IsLocal(relative) || relative == "." {
		return fmt.Errorf("purge target is not a local child")
	}
	at := ""
	for _, part := range strings.Split(filepath.Clean(relative), string(filepath.Separator)) {
		at = filepath.Join(at, part)
		info, err := root.Lstat(at)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || isMemoryReparsePoint(info) {
			return fmt.Errorf("purge target traverses a link or reparse point")
		}
		if at != filepath.Clean(relative) && !info.IsDir() {
			return fmt.Errorf("purge parent is not a directory")
		}
	}
	return nil
}

func (s *diskStore) removePurgePath(base, relative string) error {
	if err := ensureMemoryDirectory(base, false); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := ensurePurgePath(root, relative); err != nil {
		return err
	}
	if s.purgeStep != nil {
		if err := s.purgeStep(base, relative); err != nil {
			return err
		}
	}
	if err := root.RemoveAll(relative); err != nil {
		return err
	}
	if _, err := root.Lstat(relative); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("purge target still exists")
	}
	return securematerial.SyncDirectory(base)
}

// New deletions fence admissions and memory; resumed deletions are already
// tombstoned, so none of their operations can start or be restored. Other
// owners commit operation files atomically. An unavailable read defers cleanup.
// Read operations even when memory has never been opened this process.
// It never initializes/replays memory work just to delete its owner.
func (s *Service) prepareSessionPurge(record *sessionDeletionRecord) error {
	targets := map[string]bool{}
	for _, id := range record.Sessions {
		targets[id] = true
	}
	operations, err := s.memory.disk.scanOperations()
	if err != nil {
		return err
	}
	purge := &sessionPurgeRecord{Operations: []string{}}
	for _, operation := range operations {
		if !targets[operation.View.SessionID] {
			continue
		}
		if !memoryOperationTerminal(operation.View.State) || !operation.View.Durable {
			return fmt.Errorf("memory operation %s has an unfinished or unknown outcome", operation.View.ID)
		}
		purge.Operations = append(purge.Operations, operation.View.ID)
	}
	claims := []nativeSourceClaim{}
	for _, id := range record.Sessions {
		if !sessionName.MatchString(id) {
			continue
		}
		for _, store := range []*diskStore{s.store, {root: s.store.internalArchiveRoot()}} {
			var meta sessionMeta
			err := store.readSessionMeta(id, &meta)
			if os.IsNotExist(err) {
				continue
			} // absent here: the other store may own an archived copy
			if err != nil || meta.ID != id || !validSessionMeta(meta) {
				return fmt.Errorf("session %s ownership is unavailable", id)
			}
			owner := metaAgentOwner(meta)
			if meta.Native != nil {
				claims = append(claims, nativeSourceClaim{Version: "1.0", Ref: meta.Native.Descriptor.Ref, Owner: owner, SessionID: id})
			}
			for _, kind := range []string{"codex", "claude", "agy"} {
				path, pathErr := store.nativeBindingPath(id, kind)
				if pathErr != nil {
					continue
				}
				var binding nativeBinding
				err := readJSON(path, &binding)
				if os.IsNotExist(err) {
					continue
				}
				if err != nil || !validNativeBinding(binding, kind) {
					return fmt.Errorf("session %s has unavailable native ownership", id)
				}
				if binding.State == nativeStatePending || binding.State == nativeStateSuspect {
					if turns, err := store.load(id); err != nil || !nativeCallEnded(binding, turns) {
						return fmt.Errorf("session %s has unresolved native delivery", id)
					}
				}
				if meta.Native != nil {
					continue
				} // imported binding already has a profile-specific claim
				nativeIDs := []string{binding.NativeID}
				for _, retired := range binding.Retired {
					nativeIDs = append(nativeIDs, retired.NativeID)
				}
				for _, nativeID := range nativeIDs {
					if nativeID != "" {
						claims = append(claims, nativeSourceClaim{Version: "1.0", Ref: agentkit.NativeSessionRef{Kind: agentkit.Kind(kind), ID: nativeID}, Owner: owner, SessionID: id})
					}
				}
			}
		}
	}
	sort.Strings(purge.Operations)
	record.Purge, record.NativeClaims = purge, claims
	return s.prepareSessionMemoryDialogs(record)
}

// No admission or memory lock is held across directory IO. A root-specific
// purge mutex serializes retries; the durable tombstone forbids new work and
// internal archive moves. Compaction is independently fenced per session.
func (s *Service) purgeSessionRecord(record sessionDeletionRecord) error {
	if !validSessionDeletion(record, record.SessionID) || record.Purge == nil {
		return fmt.Errorf("purge has no valid durable intent")
	}
	if record.Purge.Complete && record.Purge.DialogPrivacyComplete {
		return nil
	}
	if !record.Purge.DialogPrivacyComplete {
		if record.Purge.MemoryDialogs == nil {
			return fmt.Errorf("memory dialog ownership has not been proven")
		}
		byOwner := map[AgentOwner][]string{}
		for _, scope := range record.Purge.MemoryDialogs {
			byOwner[scope.Owner] = append(byOwner[scope.Owner], scope.SessionID)
		}
		for owner, ids := range byOwner {
			store, err := newScopedMemoryStore(s.memory.directory, s.store.root, owner)
			if err != nil {
				return err
			}
			if err := store.purgeDialogStates(s.ctx, record.SessionID, ids, s.store.removePurgePath); err != nil {
				return err
			}
		}
		record.Purge.DialogPrivacyComplete = true
		if err := s.store.saveSessionDeletion(record); err != nil {
			return err
		}
	}
	for _, operation := range record.Purge.Operations {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		// Readers may have listed this file already. Only this proven terminal
		// ID may disappear during their read; shared memory is never locked on IO.
		s.memory.disk.purging.Store(operation, struct{}{})
		err := s.store.removePurgePath(s.memory.disk.root, filepath.Join("operations", operation+".json"))
		if err != nil {
			return err
		}
	}
	for _, id := range record.Sessions {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if !sessionName.MatchString(id) {
			continue
		} // external legacy source is not ours
		lock := s.archive.sessionMaintenanceLock(id)
		lock.Lock()
		err := s.store.removePurgePath(s.store.root, id)
		lock.Unlock()
		if err != nil {
			return err
		}
		for _, relative := range []string{filepath.Join("worker-jobs", id), filepath.Join("context-checkpoints", id), filepath.Join("history-index", id+".json")} {
			if err := s.store.removePurgePath(s.store.root, relative); err != nil {
				return err
			}
		}
		relative := filepath.Join(filepath.Base(s.store.root)+"-archive", "internal", id)
		if err := s.store.removePurgePath(filepath.Dir(s.store.root), relative); err != nil {
			return err
		}
	}
	record.Purge.Complete = true
	return s.store.saveSessionDeletion(record)
}

var errTurnUnsettled = errors.New("has an unfinished or unknown turn")

// A pre-intent tombstone is upgraded only after its remaining records prove
// settled work. Unlike ordinary recovery this does not rewrite an uncertain
// turn or dispatch anything. Missing already-removed directories are harmless.
func (s *Service) validateLegacySessionPurge(record sessionDeletionRecord) error {
	targets := map[string]bool{}
	for _, id := range record.Sessions {
		targets[id] = true
	}
	parents := map[string]string{}
	present, stopped := map[string]bool{}, map[string]bool{}
	// Ephemeral intermediate controllers have no directory, but their indexed
	// parent edge is still needed to prove a persisted descendant's ownership.
	for id, entry := range s.store.readInternalIndex().entries {
		if targets[id] {
			parents[id] = entry.Parent
		}
	}
	for id, conv := range s.sessionsSnapshot() {
		if !targets[id] {
			continue
		}
		conv.mu.Lock()
		if conv.meta.Internal != nil {
			parents[id] = conv.meta.Internal.ParentSessionID
		}
		conv.mu.Unlock()
	}
	stores := []*diskStore{s.store, {root: s.store.internalArchiveRoot()}}
	for _, id := range record.Sessions {
		if !sessionName.MatchString(id) {
			continue
		}
		lock := s.archive.sessionMaintenanceLock(id)
		lock.Lock()
		err := func() error {
			defer lock.Unlock()
			if err := s.ctx.Err(); err != nil {
				return err
			}
			for _, store := range stores {
				if err := ensureMemoryDirectory(store.root, false); os.IsNotExist(err) {
					continue
				} else if err != nil {
					return err
				}
				info, err := os.Lstat(filepath.Join(store.root, id))
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return err
				}
				if !info.IsDir() || isMemoryReparsePoint(info) || info.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("session %s is not a plain directory", id)
				}
				var meta sessionMeta
				if err := store.readSessionMeta(id, &meta); err != nil || !validSessionMeta(meta) || meta.ID != id {
					return fmt.Errorf("session %s has invalid ownership metadata", id)
				}
				if id != record.SessionID && (meta.Internal == nil || !targets[meta.Internal.ParentSessionID]) {
					return fmt.Errorf("session %s is not an owned descendant", id)
				}
				if id == record.SessionID && meta.Internal != nil {
					return fmt.Errorf("deletion root is an internal session")
				}
				present[id] = true
				if meta.Internal != nil {
					if parent, ok := parents[id]; ok && parent != meta.Internal.ParentSessionID {
						return fmt.Errorf("session %s has conflicting parent edges", id)
					}
					parents[id] = meta.Internal.ParentSessionID
				}
				if s.store.purgeValidate != nil {
					if err := s.store.purgeValidate(id); err != nil {
						return err
					}
				}
				turns, err := store.load(id)
				if err != nil {
					return err
				}
				for _, turn := range turns {
					if deletionTurnUncertain(turn) {
						return fmt.Errorf("session %s %w", id, errTurnUnsettled)
					}
				}
				var queue messageQueue
				err = readJSON(filepath.Join(store.root, id, "message-queue.json"), &queue)
				if err != nil && !os.IsNotExist(err) {
					return err
				}
				if err == nil {
					if queue.Schema != messageQueueSchema {
						return fmt.Errorf("session %s has invalid queue", id)
					}
					for _, item := range queue.Items {
						if !queueTerminal(item.State) {
							return fmt.Errorf("session %s has pending or unknown queued delivery", id)
						}
					}
				}
			}
			return s.store.validatePurgeWorkerJournal(id, stopped)
		}()
		if err != nil {
			return err
		}
	}
	// Only the turns checked above show what a stopped subagent did.
	for id := range stopped {
		if !present[id] {
			return fmt.Errorf("stopped subagent %s has no session to verify", id)
		}
	}
	for id := range present {
		seen := map[string]bool{}
		for current := id; current != record.SessionID; current = parents[current] {
			if current == "" || !targets[current] || seen[current] {
				return fmt.Errorf("session %s does not descend from deletion root", id)
			}
			seen[current] = true
		}
	}
	return nil
}

func (s *Service) prepareResumedSessionPurge(id string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	record, err := s.store.readSessionDeletion(id)
	if err != nil {
		return err
	}
	if record.Purge == nil || record.Purge.MemoryDialogs == nil {
		if record.Purge == nil {
			if err := s.validateLegacySessionPurge(record); err != nil {
				if errors.Is(err, errTurnUnsettled) {
					record.Unsettled = true
					return errors.Join(err, s.store.saveSessionDeletion(record))
				}
				return err
			}
			if err := s.prepareSessionPurge(&record); err != nil {
				return err
			}
		} else if err := s.prepareSessionMemoryDialogs(&record); err != nil {
			return err
		}
		// Native imports hold this mutex while discovering legacy ownership.
		// Publish claims before their source bindings can disappear, after every
		// in-flight legacy ownership reader has completed.
		s.nativeImports.mu.Lock()
		defer s.nativeImports.mu.Unlock()
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if err := s.store.saveSessionDeletion(record); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) startSessionDeletionMaintenance(ready <-chan struct{}) {
	done := make(chan struct{})
	s.deletionMaintenanceDone = done
	go func() {
		defer close(done)
		if ready != nil {
			select {
			case <-ready:
			case <-s.ctx.Done():
				return
			}
		}
		// Only startup tombstones are visited. New deletes synchronously purge.
		ids := []string{}
		for id := range s.deletedAtStartup {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if s.ctx.Err() != nil {
				return
			}
			lock := s.sessionPurgeLock(id)
			lock.Lock()
			err := func() error {
				defer lock.Unlock()
				if err := s.beginSessionPurge(); err != nil {
					return err
				}
				defer s.purgeRunning.Done()
				// Descendants share the parent's marker; they have no independent intent.
				if _, err := os.Lstat(filepath.Join(s.store.deletionDirectory(), id+".json")); err != nil {
					if os.IsNotExist(err) {
						return nil
					}
					return err
				}
				if record, err := s.store.readSessionDeletion(id); err == nil && record.Unsettled {
					return nil
				}
				if err := s.prepareResumedSessionPurge(id); err != nil {
					return err
				}
				record, err := s.store.readSessionDeletion(id)
				if err != nil {
					return err
				}
				return s.purgeSessionRecord(record)
			}()
			if err != nil {
				log.Printf("Conversation data cleanup deferred for %s: %v", id, err)
			}
		}
	}()
}

func (s *diskStore) validatePurgeWorkerJournal(id string, stopped map[string]bool) error {
	dir := filepath.Join(s.workerRoot(), id)
	for _, path := range []string{s.workerRoot(), dir} {
		if err := ensureMemoryDirectory(path, false); err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	records := map[string]bool{}
	active := []string{}
	for _, entry := range entries {
		name := entry.Name()
		ext := filepath.Ext(name)
		jobID := strings.TrimSuffix(name, ext)
		if !workerJobName.MatchString(jobID) {
			continue
		}
		if ext == workerActiveSuffix {
			active = append(active, jobID)
			continue
		}
		if ext != ".json" {
			continue
		}
		var record workerRecord
		if err := readJSON(filepath.Join(dir, name), &record); err != nil {
			return err
		}
		if record.View.ID != jobID || validateWorkerRecord(record, id) != nil || !workerTerminal(record.View.State) || !record.View.Durable {
			return fmt.Errorf("session %s has an unresolved worker journal", id)
		}
		// Without tools a stopped job cannot have changed anything.
		if record.View.Result.Uncertain && record.Request.ToolScope == workerToolScopeAgent {
			stopped[record.View.Child.SessionID] = true
		}
		records[jobID] = true
	}
	for _, jobID := range active {
		if !records[jobID] {
			return fmt.Errorf("session %s has a worker claim without its receipt", id)
		}
	}
	return nil
}

func (s *Service) sessionPurgeLock(id string) *sync.Mutex {
	lock, _ := s.purgeLocks.LoadOrStore(id, new(sync.Mutex))
	return lock.(*sync.Mutex)
}

// Close seals registration with the admission gate, then waits outside it.
// A slow purge cannot block unrelated model admissions or memory calls.
func (s *Service) beginSessionPurge() error {
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	s.purgeRunning.Add(1)
	s.admissions.RUnlock()
	return nil
}

// Capture immutable owner identities before their session directories disappear.
func (s *Service) prepareSessionMemoryDialogs(record *sessionDeletionRecord) error {
	owners := map[string]AgentOwner{}
	targets := map[string]bool{}
	for _, id := range record.Sessions {
		if sessionName.MatchString(id) {
			targets[id] = true
		}
	}
	add := func(id string, owner AgentOwner) error {
		if previous, ok := owners[id]; ok && previous != owner {
			return fmt.Errorf("conflicting memory owner for %s", id)
		}
		if !validAgentOwner(owner) {
			return fmt.Errorf("invalid memory owner for %s", id)
		}
		owners[id] = owner
		return nil
	}
	for _, claim := range record.NativeClaims {
		if targets[claim.SessionID] {
			if err := add(claim.SessionID, claim.Owner); err != nil {
				return err
			}
		}
	}
	for id, conv := range s.sessionsSnapshot() {
		if targets[id] {
			conv.mu.Lock()
			owner := metaAgentOwner(conv.meta)
			conv.mu.Unlock()
			if err := add(id, owner); err != nil {
				return err
			}
		}
	}
	for id := range targets {
		for _, store := range []*diskStore{s.store, {root: s.store.internalArchiveRoot()}} {
			var meta sessionMeta
			err := store.readSessionMeta(id, &meta)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil || !validSessionMeta(meta) || meta.ID != id {
				return fmt.Errorf("memory ownership metadata unavailable for %s", id)
			}
			if err := add(id, metaAgentOwner(meta)); err != nil {
				return err
			}
		}
	}
	// Ephemeral service controllers inherit the parent's owner and never have
	// a session directory. Their exact indexed edge was proved before intent.
	index := s.store.readInternalIndex().entries
	for progress := true; progress; {
		progress = false
		for id := range targets {
			if _, ok := owners[id]; ok {
				continue
			}
			entry, ok := index[id]
			if !ok || !entry.InMemory {
				continue
			}
			if owner, ok := owners[entry.Parent]; ok {
				owners[id] = owner
				progress = true
			}
		}
	}
	scopes := []sessionMemoryDialog{}
	for _, id := range record.Sessions {
		if !targets[id] {
			continue
		}
		owner, ok := owners[id]
		if !ok {
			return fmt.Errorf("memory dialog owner unavailable for %s; cleanup pending", id)
		}
		scopes = append(scopes, sessionMemoryDialog{SessionID: id, Owner: owner})
	}
	record.Purge.MemoryDialogs = scopes
	return nil
}
