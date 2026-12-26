// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

const sessionDeletionSchema = "mdx-agent-session-deletion/1"

var archivedSessionName = regexp.MustCompile(`^legacy-[a-f0-9]{24}$`)

// SessionDeletion removes local conversation data. Shared Smart Memory and
// external CLI/legacy sources remain independent and are not erased.
type SessionDeletion struct {
	SessionID string `json:"session_id"`
	Deleted   bool   `json:"deleted"`
}

type sessionDeletionRecord struct {
	Schema       string              `json:"schema"`
	SessionID    string              `json:"session_id"`
	Sessions     []string            `json:"sessions"`
	DeletedAt    time.Time           `json:"deleted_at"`
	Purge        *sessionPurgeRecord `json:"purge,omitempty"`
	NativeClaims []nativeSourceClaim `json:"native_claims,omitempty"`
}

func validDeletedSessionID(id string) bool {
	return sessionName.MatchString(id) || archivedSessionName.MatchString(id)
}

func (s *diskStore) deletionDirectory() string { return filepath.Join(s.root, "deleted-sessions") }

func (s *diskStore) saveSessionDeletion(record sessionDeletionRecord) error {
	if err := ensureMemoryDirectory(s.root, false); err != nil {
		return err
	}
	if err := ensureMemoryDirectory(s.deletionDirectory(), true); err != nil {
		return err
	}
	return s.commit(filepath.Join(s.deletionDirectory(), record.SessionID+".json"), record)
}

func (s *diskStore) deletedSessions() (map[string]bool, error) {
	deleted := map[string]bool{}
	if err := ensureMemoryDirectory(s.deletionDirectory(), false); err != nil {
		if os.IsNotExist(err) {
			return deleted, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(s.deletionDirectory())
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if entry.IsDir() || id == entry.Name() || !validDeletedSessionID(id) {
			continue
		}
		// Even a damaged marker must not resurrect its named conversation or
		// make every other conversation unavailable. Only a valid record can
		// additionally hide the exact internal descendants captured at deletion.
		deleted[id] = true
		var record sessionDeletionRecord
		err := readJSON(filepath.Join(s.deletionDirectory(), entry.Name()), &record)
		valid := err == nil && record.Schema == sessionDeletionSchema && record.SessionID == id && !record.DeletedAt.IsZero() && len(record.Sessions) > 0
		containsRoot := false
		for _, childID := range record.Sessions {
			valid = valid && (childID == id || sessionName.MatchString(childID))
			containsRoot = containsRoot || childID == id
		}
		if !valid || !containsRoot {
			log.Printf("Conversation deletion: retained marker for %q has unavailable descendant metadata", id)
			continue
		}
		for _, childID := range record.Sessions {
			deleted[childID] = true
		}
	}
	return deleted, nil
}

func (s *Service) sessionDeleted(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deleted[id]
}

func (s *Service) sessionsSnapshot() map[string]*conversation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := make(map[string]*conversation, len(s.sessions))
	for sessionID, conv := range s.sessions {
		all[sessionID] = conv
	}
	return all
}

// DeleteSession is an administrative history operation, not a cancellation.
// The API also fences its scheduler before calling this method. The admission
// gate prevents a message, upload, worker or memory operation from being
// committed between the pending-work check and the single durable marker.
func (s *Service) DeleteSession(id string) (SessionDeletion, error) {
	return s.DeleteSessionAfterCommit(id, nil)
}

// DeleteSessionAfterCommit invokes afterCommit as soon as the deletion marker
// is durable (or already present) and before background disk/memory purge IO.
// Callers may release scheduler locks inside afterCommit without holding them
// across large archive removals.
func (s *Service) DeleteSessionAfterCommit(id string, afterCommit func()) (SessionDeletion, error) {
	lock := s.sessionPurgeLock(id)
	lock.Lock()
	defer lock.Unlock()
	if err := s.beginSessionPurge(); err != nil {
		return SessionDeletion{}, err
	}
	defer s.purgeRunning.Done()
	defer s.archive.holdMaintenance(slices.Collect(maps.Keys(s.deletionTargetsWithUnopened(id, s.sessionsSnapshot()))))()
	var result SessionDeletion
	var err error
	if s.sessionDeleted(id) {
		result = SessionDeletion{SessionID: id, Deleted: true}
		if afterCommit != nil {
			afterCommit()
		}
		err = s.prepareResumedSessionPurge(id)
		if err != nil {
			err = &Error{Code: "storage", Detail: fmt.Sprintf("conversation is hidden; local data cleanup is pending: %v", err)}
		}
	} else {
		result, err = s.deleteSessionLogical(id)
		if err == nil && afterCommit != nil {
			afterCommit()
		}
	}
	if err != nil {
		return result, err
	}
	record, err := s.store.readSessionDeletion(id)
	if err == nil {
		err = s.purgeSessionRecord(record)
	}
	if err != nil {
		return result, &Error{Code: "storage", Detail: fmt.Sprintf("conversation is hidden; local data cleanup is pending: %v", err)}
	}
	return result, nil
}

// lockForDeletion waits until no admission is under way instead of queueing
// for the gate: a queued writer stops every chat, and an admission may be
// waiting for the answer of its provider.
func (s *Service) lockForDeletion() (unlock func()) {
	for wait := time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		s.instances.Lock()
		if s.admissions.TryLock() {
			return func() {
				s.admissions.Unlock()
				s.instances.Unlock()
			}
		}
		s.instances.Unlock()
		time.Sleep(wait)
	}
}

func (s *Service) deleteSessionLogical(id string) (SessionDeletion, error) {
	// Journals and history are read before the gate that stops every chat. Only
	// sessions created since can join the targets, and none of them is unread.
	if root, err := s.lookup(id); err == nil && root.meta.Internal == nil {
		var owners []string
		for target := range s.deletionTargetsWithUnopened(id, s.sessionsSnapshot()) {
			// One whose metadata is unreadable stays unopened and is hidden
			// with its parent: nothing of it can run in this process.
			if conv, err := s.lookup(target); err == nil {
				s.load(conv)
			}
			owners = append(owners, target)
		}
		s.ensureWorkerLedgers(owners...)
	}
	saved, savedErr := s.readSavedOperations()
	defer s.lockForDeletion()()
	result := SessionDeletion{SessionID: id, Deleted: true}
	if s.isClosed() {
		return SessionDeletion{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if s.sessionDeleted(id) {
		return result, nil
	}
	root, err := s.lookup(id)
	if err != nil {
		return SessionDeletion{}, err
	}
	root.mu.Lock()
	internal := root.meta.Internal != nil
	root.mu.Unlock()
	if internal {
		return SessionDeletion{}, &Error{Code: "conflict", Detail: "an internal worker conversation belongs to its parent; delete the parent conversation instead"}
	}

	all, settled := s.sessionsSnapshot(), map[string]bool{}
	targets := s.deletionTargetsWithUnopened(id, all)
	for sessionID := range targets {
		conv := all[sessionID]
		if conv == nil {
			continue
		}
		s.loadPrepared(conv)
		conv.mu.Lock()
		// An ended turn runs nothing, whatever became of its last action.
		busy := conv.active != nil
		for _, turn := range conv.turns {
			busy = busy || turn.State == "running"
		}
		unsaved := conv.pendingWrite != nil
		queued := false
		for _, item := range conv.queue.Items {
			queued = queued || !queueTerminal(item.State)
		}
		conv.mu.Unlock()
		if busy {
			return SessionDeletion{}, &Error{Code: "busy", Detail: "conversation or one of its workers is still running; stop it and wait for completion before deleting history"}
		}
		if unsaved {
			return SessionDeletion{}, &Error{Code: "storage", Detail: "the last turn of this conversation could not be saved yet; free some disk space or restart Multidex, then delete it"}
		}
		if queued {
			return SessionDeletion{}, &Error{Code: "busy", Detail: "conversation has pending or failed queued messages; cancel them before deleting history"}
		}
		settled[sessionID] = true
	}
	s.workers.mu.Lock()
	defer s.workers.mu.Unlock()
	for sessionID := range targets {
		if _, unread := s.workers.unread[sessionID]; unread {
			return SessionDeletion{}, &Error{Code: "busy", Detail: "conversation worker journal has not been read yet; retry the deletion"}
		}
	}
	for _, entry := range s.workers.jobs {
		if targets[entry.record.View.ParentSessionID] && (entry.running || !workerTerminal(entry.record.View.State) || !entry.record.View.Durable) {
			return SessionDeletion{}, &Error{Code: "busy", Detail: "conversation has an unfinished worker job; wait for its durable completion before deleting history"}
		}
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	for _, record := range s.memory.operations {
		if targets[record.View.SessionID] && (!memoryOperationTerminal(record.View.State) || !record.View.Durable) {
			return SessionDeletion{}, &Error{Code: "busy", Detail: "conversation has an unfinished memory operation; wait for its durable completion before deleting history"}
		}
	}
	ids := make([]string, 0, len(targets))
	for sessionID := range targets {
		ids = append(ids, sessionID)
	}
	sort.Strings(ids)
	record := sessionDeletionRecord{Schema: sessionDeletionSchema, SessionID: id, Sessions: ids, DeletedAt: time.Now().UTC()}
	if err := s.validateSessionPurge(record, settled); err != nil {
		return SessionDeletion{}, &Error{Code: "storage", Detail: fmt.Sprintf("verify conversation data for deletion: %v", err)}
	}
	if savedErr == nil || s.memory.initialized {
		savedErr = s.prepareSessionPurge(&record, s.memory.savedLocked(saved), false)
	}
	if savedErr != nil {
		return SessionDeletion{}, &Error{Code: "storage", Detail: fmt.Sprintf("verify conversation data for deletion: %v", savedErr)}
	}
	for _, sessionID := range ids {
		s.closeNativeRuntime(sessionID, "")
	}
	if err := s.store.saveSessionDeletion(record); err != nil {
		return SessionDeletion{}, &Error{Code: "storage", Detail: fmt.Sprintf("delete conversation history: %v", err)}
	}
	s.mu.Lock()
	for sessionID := range targets {
		s.deleted[sessionID] = true
		delete(s.sessions, sessionID)
		delete(s.unreadInternal, sessionID)
		delete(s.openedInternal, sessionID)
		delete(s.archivePending, sessionID)
	}
	s.mu.Unlock()
	removedJobs := map[string]bool{}
	for jobID, entry := range s.workers.jobs {
		if targets[entry.record.View.ParentSessionID] {
			removedJobs[jobID] = true
			delete(s.workers.jobs, jobID)
			delete(s.workers.byRequest, workerRequestKey(entry.record.View.ParentSessionID, entry.record.View.ParentTurnID, entry.record.View.RequestID))
		}
	}
	queued := s.workers.queue[:0]
	for _, jobID := range s.workers.queue {
		if !removedJobs[jobID] {
			queued = append(queued, jobID)
		}
	}
	s.workers.queue = queued
	for sessionID := range targets {
		delete(s.workers.recoveryBlocked, sessionID)
		for _, jobID := range s.workers.owned[sessionID] {
			if s.workers.identities[jobID]--; s.workers.identities[jobID] <= 0 {
				delete(s.workers.identities, jobID)
			}
		}
		delete(s.workers.owned, sessionID)
	}
	for operationID, operation := range s.memory.operations {
		if targets[operation.View.SessionID] {
			delete(s.memory.operations, operationID)
			delete(s.memory.done, operationID)
		}
	}
	return result, nil
}
