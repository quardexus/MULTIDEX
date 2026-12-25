// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"fmt"
	"log"
	"slices"
	"sort"
	"time"
)

// Keep the filesystem identity even when JSON or immutable bindings are bad.
// Rejected records never enter the executable/observable worker indexes, and
// remain untouched on disk for diagnosis or restoration by a compatible host.
type workerRecoveryRecord struct {
	parentID string
	id       string
	record   workerRecord
	err      error
}

func (record workerRecoveryRecord) identities() []string {
	ids := []string{record.id}
	if workerJobName.MatchString(record.record.View.ID) && record.record.View.ID != record.id {
		ids = append(ids, record.record.View.ID)
	}
	return ids
}

func (record workerRecoveryRecord) requestKeys() []string {
	view := record.record.View
	if view.ParentTurnID == "" {
		return nil
	}
	var keys []string
	for _, requestID := range []string{view.RequestID, record.record.Request.RequestID} {
		if requestID == "" {
			continue
		}
		key := workerRequestKey(record.parentID, view.ParentTurnID, requestID)
		if len(keys) == 0 || keys[0] != key {
			keys = append(keys, key)
		}
	}
	return keys
}

// restoreWorkers lists every owner journal without opening its records and
// reads only those that may hold unfinished work, those of conversations
// already loaded and their ancestors. Other journals are read on first use.
func (s *Service) restoreWorkers() {
	journals, stamped, err := s.store.listWorkers()
	if err != nil {
		// History and memory observation remain available even if the entire
		// worker journal is unreadable. No worker can be safely admitted then.
		s.workers.recoveryUnavailable = true
		detail, _ := clipUTF8(err.Error(), 1024)
		log.Printf("Worker recovery: journal is unavailable; new jobs of earlier turns are blocked: %s", detail)
		return
	}
	var owners []string
	listedAll := true
	for _, journal := range journals {
		if s.sessionDeleted(journal.parentID) {
			continue
		}
		if journal.err != nil {
			listedAll = false
			s.workers.recoveryBlocked[journal.parentID] = true
			detail, _ := clipUTF8(journal.err.Error(), 1024)
			log.Printf("Worker recovery: skipped job %q in session %q; new worker admission is blocked: %s", "", journal.parentID, detail)
			continue
		}
		s.workers.unread[journal.parentID] = journal
		s.workers.owned[journal.parentID] = slices.Clip(journal.jobs)
		for _, id := range journal.jobs {
			s.workers.identities[id]++
		}
		if !stamped || len(journal.active) > 0 || s.readWorkerJournalAtStartup(journal.parentID) {
			owners = append(owners, journal.parentID)
		}
	}
	// All sides of a listed collision are rejected whichever journal is read
	// first, and both owners are blocked now, as a full read did.
	for owner, journal := range s.workers.unread {
		for _, id := range journal.jobs {
			if s.workers.identities[id] > 1 {
				s.workers.invalid[id] = true
				s.workers.recoveryBlocked[owner] = true
			}
		}
	}
	s.workers.recoveryMu.Lock()
	// A job that could not be settled blocks its conversation alone; the loader
	// has logged it, and the others stay available.
	readAll, err := s.loadWorkerOwners(owners)
	s.workers.recoveryMu.Unlock()
	if !stamped {
		// The stamp promises that every unfinished record has its marker. A
		// journal or record that could not be read may hide one without it.
		if !listedAll || !readAll || err != nil {
			log.Printf("Worker recovery: journal stamp withheld because a journal or record was unreadable; the next startup reads every record again")
		} else if err := s.store.stampWorkerLedger(); err != nil {
			detail, _ := clipUTF8(err.Error(), 1024)
			log.Printf("Worker recovery: journal stamp was not saved; the next startup reads every record again: %s", detail)
		}
	}
}

// Journals of conversations already loaded are read at startup, and so are
// journals without a conversation: no later use can reach them, and a full
// read rejected their records, and every identity they name, at once. An
// indexed internal owner is not opened here; its journal waits for first use.
func (s *Service) readWorkerJournalAtStartup(id string) bool {
	conv := s.peek(id)
	if conv == nil {
		return !s.internalUnopened(id)
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	return conv.loaded
}

// workerOwnerChain is owner followed by the owners of its subagent ancestors,
// whose jobs decide whether its own jobs may be exposed.
func (s *Service) workerOwnerChain(owner string) []string {
	var chain []string
	for id, seen := owner, map[string]bool{}; id != "" && !seen[id]; {
		seen[id] = true
		chain = append(chain, id)
		conv, err := s.lookup(id)
		if err != nil || conv.meta.Internal == nil || conv.meta.Internal.Kind != "subagent" {
			break
		}
		id = conv.meta.Internal.ParentSessionID
	}
	return chain
}

// ensureWorkerLedgers reads still unread owner journals before any of their
// jobs can be observed or admitted. Callers hold no worker, admission, write
// or conversation lock: validating a journal may load history.
func (s *Service) ensureWorkerLedgers(owners ...string) {
	s.workers.mu.Lock()
	pending := false
	for _, owner := range owners {
		_, unread := s.workers.unread[owner]
		pending = pending || unread
	}
	s.workers.mu.Unlock()
	if !pending {
		return
	}
	s.workers.recoveryMu.Lock()
	defer s.workers.recoveryMu.Unlock()
	// After startup a failed restart write blocks only its owner; the loader
	// has already logged it.
	_, _ = s.loadWorkerOwners(owners)
}

// loadWorkerOwners reads the unread journals of owners and of the ancestors
// their jobs depend on, then applies the rules of a full read to exactly those
// records. Callers hold recoveryMu; workers.mu is never held across file IO.
// readAll is false when a record could not be read. The first failed restart
// write is returned after the others are applied.
func (s *Service) loadWorkerOwners(owners []string) (readAll bool, err error) {
	chains := make([][]string, 0, len(owners))
	for _, owner := range owners {
		chains = append(chains, s.workerOwnerChain(owner))
	}
	selected := map[string]bool{}
	var journals []workerJournal
	s.workers.mu.Lock()
	for _, chain := range chains {
		for _, id := range chain {
			if journal, ok := s.workers.unread[id]; ok && !selected[id] {
				selected[id] = true
				journals = append(journals, journal)
			}
		}
	}
	s.workers.mu.Unlock()
	if len(journals) == 0 {
		return true, nil
	}
	records, readAll := s.store.readWorkers(journals)
	retained := records[:0]
	for _, candidate := range records {
		if !s.sessionDeleted(candidate.parentID) {
			retained = append(retained, candidate)
		}
	}
	records = retained
	// Only active/crash recovery needs transcript proofs at startup. Historical
	// terminal ledgers reserve their identities now and prove their exact owner
	// and child when that owner or its worker results are actually requested.
	eager := map[string]bool{}
	for _, candidate := range records {
		parent, err := s.lookup(candidate.parentID)
		if err != nil {
			continue
		}
		parent.mu.Lock()
		loaded := parent.loaded
		parent.mu.Unlock()
		// An unopened child is not loaded; do not read it to find that out.
		if child := s.peek(candidate.record.View.Child.SessionID); child != nil {
			child.mu.Lock()
			loaded = loaded || child.loaded
			child.mu.Unlock()
		}
		if loaded || !workerTerminal(candidate.record.View.State) {
			for parent != nil && !eager[parent.meta.ID] {
				eager[parent.meta.ID] = true
				if parent.meta.Internal == nil || parent.meta.Internal.Kind != "subagent" {
					break
				}
				parent, _ = s.lookup(parent.meta.Internal.ParentSessionID)
			}
		}
	}
	// A full read proved an eager owner's ancestors in the same pass. An
	// ancestor journal read earlier may still wait for its deferred proof.
	var earlier []string
	for owner := range eager {
		if !selected[owner] {
			earlier = append(earlier, owner)
		}
	}
	sort.Strings(earlier)
	for _, owner := range earlier {
		s.recoverWorkerOwner(owner, map[string]bool{})
	}
	// Counts start from the listing of every journal: file names are record
	// identities. Content that names another identity adds to its count, and
	// identities rejected by earlier loads or proofs stay rejected.
	ids, requests, rejected := map[string]int{}, map[string]int{}, map[string]bool{}
	count := func(id string) {
		if _, seen := ids[id]; !seen {
			ids[id], rejected[id] = s.workers.identities[id], s.workers.invalid[id]
		}
	}
	s.workers.mu.Lock()
	for _, candidate := range records {
		for _, id := range candidate.identities() {
			count(id)
		}
	}
	for owner := range selected {
		if conv, err := s.lookup(owner); err == nil && conv.meta.Internal != nil && conv.meta.Internal.Kind == "subagent" {
			count(conv.meta.Internal.JobID)
		}
	}
	s.workers.mu.Unlock()
	claims := map[string]bool{}
	for _, candidate := range records {
		for _, id := range candidate.identities()[1:] {
			ids[id]++
			claims[id] = true
		}
		for _, key := range candidate.requestKeys() {
			requests[key]++
		}
	}
	// Validate every identity before indexing or writing any recovery outcome.
	// All sides of a collision are rejected, independent of directory/time order.
	invalidIDs := map[string]bool{}
	for i := range records {
		candidate := &records[i]
		if candidate.err == nil {
			for _, id := range candidate.identities() {
				if ids[id] > 1 || rejected[id] {
					candidate.err = fmt.Errorf("duplicated worker job identity")
				}
			}
			for _, key := range candidate.requestKeys() {
				if requests[key] > 1 {
					candidate.err = fmt.Errorf("duplicated worker request identity")
				}
			}
		}
		if candidate.err == nil {
			_, hash, err := canonicalWorkerPacket(candidate.record.Request)
			if err != nil || hash != candidate.record.View.PacketSHA256 {
				candidate.err = fmt.Errorf("worker packet hash differs")
			} else if parent, err := s.lookup(candidate.parentID); err != nil {
				candidate.err = fmt.Errorf("worker owner is unavailable")
			} else if internal := parent.meta.Internal; internal != nil && internal.Kind == "memory_submission" {
				// Namespace ownership is metadata, not a deferred transcript proof.
				// Never reserve a controller job under a different public owner.
				target, err := s.lookup(internal.ParentSessionID)
				if err != nil || target.meta.Internal != nil || metaAgentOwner(target.meta) != metaAgentOwner(parent.meta) {
					candidate.err = fmt.Errorf("memory submission controller owner differs")
				}
			}
			if candidate.err == nil && eager[candidate.parentID] {
				candidate.err = s.validateRestoredWorker(candidate.record)
			}
		}
		if candidate.err != nil {
			for _, id := range candidate.identities() {
				invalidIDs[id] = true
			}
		}
	}
	// A full subagent may own more workers. Do not expose a descendant through a
	// missing/rejected ancestor merely because its own ledger is well formed.
	rejectDescendants := func() {
		for changed := true; changed; {
			changed = false
			for i := range records {
				candidate := &records[i]
				if candidate.err != nil {
					continue
				}
				var internal *InternalSession
				if parent, err := s.lookup(candidate.parentID); err == nil {
					internal = parent.meta.Internal
				}
				if internal != nil && internal.Kind == "subagent" && (invalidIDs[internal.JobID] || rejected[internal.JobID] || ids[internal.JobID] == 0) {
					candidate.err = fmt.Errorf("ancestor worker is unavailable")
					for _, id := range candidate.identities() {
						invalidIDs[id] = true
					}
					changed = true
				}
			}
		}
	}
	rejectDescendants()
	var restartErr error
	entries := make([]*workerEntry, len(records))
	for i := range records {
		candidate := &records[i]
		if candidate.err != nil {
			continue
		}
		entry := &workerEntry{record: candidate.record, done: make(chan struct{}), needsRecovery: !eager[candidate.parentID]}
		if !workerTerminal(entry.record.View.State) {
			// A journal read after startup must not be written once Close
			// returned: a replacement process may already own it.
			s.admissions.RLock()
			err := error(&Error{Code: "closed", Detail: "conversation service is closed"})
			if !s.isClosed() {
				err = s.restartWorker(entry)
			}
			s.admissions.RUnlock()
			if err != nil {
				candidate.err = err
				for _, id := range candidate.identities() {
					invalidIDs[id] = true
				}
				if restartErr == nil {
					restartErr = err
				}
				// Its descendants are rejected before any of them is written.
				rejectDescendants()
				continue
			}
		}
		entry.finish()
		entries[i] = entry
	}
	s.workers.mu.Lock()
	for i, candidate := range records {
		if candidate.err != nil {
			s.workers.recoveryBlocked[candidate.parentID] = true
			continue
		}
		view := entries[i].record.View
		s.workers.jobs[view.ID], s.workers.byRequest[workerRequestKey(view.ParentSessionID, view.ParentTurnID, view.RequestID)] = entries[i], view.ID
	}
	for id := range invalidIDs {
		s.workers.invalid[id] = true
	}
	for owner := range selected {
		delete(s.workers.unread, owner)
	}
	withdrawn := s.withdrawClaimedWorkersLocked(claims, selected)
	s.workers.mu.Unlock()
	for _, line := range withdrawn {
		log.Print(line)
	}
	rejectedRecords := map[string]bool{}
	for _, candidate := range records {
		if candidate.err != nil {
			rejectedRecords[candidate.parentID+"/"+candidate.id] = true
			detail, _ := clipUTF8(candidate.err.Error(), 1024)
			log.Printf("Worker recovery: skipped job %q in session %q; new worker admission is blocked: %s", candidate.id, candidate.parentID, detail)
		}
	}
	// Every accepted record is now terminal on disk, and a marker without a
	// record marks no job. Markers beside rejected records stay, so their
	// owners keep being read at startup. Removal is a journal write, fenced
	// like the restart writes above.
	s.admissions.RLock()
	if !s.isClosed() {
		for _, journal := range journals {
			for _, id := range journal.active {
				if !rejectedRecords[journal.parentID+"/"+id] {
					s.store.clearWorkerActive(journal.parentID, id)
				}
			}
		}
	}
	s.admissions.RUnlock()
	return readAll, restartErr
}

// restartWorker settles a job that was unfinished on disk: it adopts the
// child's durable terminal result or is interrupted by the restart.
func (s *Service) restartWorker(entry *workerEntry) error {
	view, terminal, childErr := s.workerChildView(entry.record)
	if childErr != nil {
		return childErr
	}
	if terminal && view.Result.Durable {
		entry.record.View = view
	} else {
		now := time.Now().UTC()
		entry.record.View.State = "interrupted"
		entry.record.View.Cause = "process_restart"
		entry.record.View.Error = "worker did not have a durable terminal result before process restart"
		entry.record.View.FinishedAt = &now
		entry.record.View.Result.State = "interrupted"
		entry.record.View.Result.Cause = "process_restart"
		entry.record.View.Result.Uncertain = view.Result.Uncertain
	}
	return s.saveWorkerLocked(entry)
}

// Content naming another identity rejects all sides of that collision. When
// the other side was read and exposed earlier, it is withdrawn now, with any
// restored descendant. Until then it was observable like any valid job: a
// context checkpoint built on it may have been activated, and its owner may
// have admitted new jobs. Withdrawal blocks that owner's further admission
// but undoes neither. Called with workers.mu held; returns the log lines.
func (s *Service) withdrawClaimedWorkersLocked(claims, selected map[string]bool) []string {
	var lines []string
	withdraw := func(entry *workerEntry, detail string) {
		view := entry.record.View
		delete(s.workers.jobs, view.ID)
		delete(s.workers.byRequest, workerRequestKey(view.ParentSessionID, view.ParentTurnID, view.RequestID))
		s.workers.invalid[view.ID] = true
		s.workers.recoveryBlocked[view.ParentSessionID] = true
		lines = append(lines, fmt.Sprintf("Worker recovery: withdrew job %q in session %q; new worker admission is blocked: %s", view.ID, view.ParentSessionID, detail))
	}
	// Live jobs were created by this process and cannot be restored descendants.
	settled := func(entry *workerEntry) bool { return !entry.running && workerTerminal(entry.record.View.State) }
	withdrawn := false
	for id := range claims {
		if entry := s.workers.jobs[id]; entry != nil && !selected[entry.record.View.ParentSessionID] && settled(entry) {
			withdraw(entry, "duplicated worker job identity")
			withdrawn = true
		}
	}
	for changed := withdrawn; changed; {
		changed = false
		for _, entry := range s.workers.jobs {
			// Owners of indexed jobs are open; peek keeps file IO out of this lock.
			owner := s.peek(entry.record.View.ParentSessionID)
			if owner == nil || !settled(entry) {
				continue
			}
			if internal := owner.meta.Internal; internal != nil && internal.Kind == "subagent" && s.workers.invalid[internal.JobID] {
				withdraw(entry, "ancestor worker is unavailable")
				changed = true
			}
		}
	}
	return lines
}

// ensureWorkerRecovery is called before acquiring worker/admission/write locks.
// The common no-pending path is also safe for already-admitted worker routines.
// No provider calls or ledger writes are made while validating terminal jobs.
func (s *Service) ensureWorkerRecovery(parentID string) {
	s.ensureWorkerLedgers(parentID)
	s.workers.mu.Lock()
	pending := false
	for _, entry := range s.workers.jobs {
		if entry.needsRecovery && entry.record.View.ParentSessionID == parentID {
			pending = true
			break
		}
	}
	s.workers.mu.Unlock()
	if !pending {
		return
	}
	s.workers.recoveryMu.Lock()
	defer s.workers.recoveryMu.Unlock()
	s.recoverWorkerOwner(parentID, map[string]bool{})
}

// ensureMemoryWorkerRecovery reads and proves, before the caller takes the
// admission gate, the journals whose jobs memory status and cancellation
// project while holding it: the session's own and its submission controllers'.
// Reading or proving takes the gate's read lock, and a nested read lock
// deadlocks behind a waiting Close or DeleteSession.
func (s *Service) ensureMemoryWorkerRecovery(sessionID string) {
	owners := map[string]bool{sessionID: true}
	s.mu.RLock()
	for id, conv := range s.sessions {
		if internal := conv.meta.Internal; internal != nil && internal.Kind == "memory_submission" && internal.ParentSessionID == sessionID {
			owners[id] = true
		}
	}
	s.mu.RUnlock()
	// Controllers not opened yet are known from the internal session index.
	for _, id := range s.unopenedInternalChildren(sessionID, "memory_submission") {
		owners[id] = true
	}
	if s.memory != nil {
		s.memory.mu.Lock()
		for _, record := range s.memory.operations {
			if record.View.SessionID == sessionID {
				owners[memoryWorkerScope(record).SessionID] = true
			}
		}
		s.memory.mu.Unlock()
	}
	for owner := range owners {
		s.ensureWorkerRecovery(owner)
	}
}

// recoveryMu serializes proofs; workers.mu is never held while loading history.
func (s *Service) recoverWorkerOwner(parentID string, visiting map[string]bool) {
	var ancestorErr error
	parent, err := s.lookup(parentID)
	if err != nil {
		ancestorErr = fmt.Errorf("worker owner is unavailable")
	} else if visiting[parentID] {
		ancestorErr = fmt.Errorf("worker ancestor cycle")
	} else if internal := parent.meta.Internal; internal != nil && internal.Kind == "subagent" {
		visiting[parentID] = true
		s.recoverWorkerOwner(internal.ParentSessionID, visiting)
		delete(visiting, parentID)
		s.workers.mu.Lock()
		ancestor := s.workers.jobs[internal.JobID]
		if ancestor == nil || ancestor.needsRecovery || ancestor.record.View.Child.SessionID != parentID {
			ancestorErr = fmt.Errorf("ancestor worker is unavailable")
		}
		s.workers.mu.Unlock()
	}
	s.workers.mu.Lock()
	var pending []*workerEntry
	for _, entry := range s.workers.jobs {
		if entry.needsRecovery && entry.record.View.ParentSessionID == parentID {
			pending = append(pending, entry)
		}
	}
	s.workers.mu.Unlock()
	sort.Slice(pending, func(i, j int) bool { return pending[i].record.View.ID < pending[j].record.View.ID })
	for _, entry := range pending {
		proofErr := ancestorErr
		if proofErr == nil {
			proofErr = s.validateRestoredWorker(entry.record)
		}
		view := entry.record.View
		s.workers.mu.Lock()
		if s.workers.jobs[view.ID] == entry {
			if proofErr == nil {
				entry.needsRecovery = false
			} else {
				s.workers.recoveryBlocked[parentID] = true
				s.workers.invalid[view.ID] = true
				delete(s.workers.jobs, view.ID)
				delete(s.workers.byRequest, workerRequestKey(parentID, view.ParentTurnID, view.RequestID))
			}
		}
		s.workers.mu.Unlock()
		if proofErr != nil {
			detail, _ := clipUTF8(proofErr.Error(), 1024)
			log.Printf("Worker recovery: skipped job %q in session %q; new worker admission is blocked: %s", view.ID, parentID, detail)
		}
	}
}

func (s *Service) validateRestoredWorker(record workerRecord) error {
	_, hash, err := canonicalWorkerPacket(record.Request)
	if err != nil || hash != record.View.PacketSHA256 {
		return fmt.Errorf("worker packet hash differs")
	}
	parent, err := s.lookup(record.View.ParentSessionID)
	if err != nil {
		return fmt.Errorf("worker owner is unavailable")
	}
	// Ordinary idle conversations stay lazy at startup. A worker ledger is
	// different once observed: its owner revision and exact turn must be loaded
	// before validating the durable parent/child binding, even for a terminal job.
	s.load(parent)
	parent.mu.Lock()
	ownerErr := func() error {
		if parent.storageError != "" {
			return fmt.Errorf("worker owner durable state is unavailable: %s", parent.storageError)
		}
		if err := s.validateRestoredMemorySubmissionWorker(parent, record); err != nil {
			return err
		}
		if !canOwnWorker(parent.meta) || !(hasWorkerTools(parent.meta.Mode) || ordinaryMemoryWorker(parent.meta.Mode, record.Request.Purpose)) {
			return fmt.Errorf("worker owner mode differs")
		}
		if parent.durable < record.View.ParentRevision {
			return fmt.Errorf("worker owner revision differs")
		}
		expectedDepth := 1
		if parent.meta.Internal != nil {
			expectedDepth = parent.meta.Internal.Depth + 1
		}
		// Only old analysis-only jobs with public parents may omit their depth.
		if record.View.Depth != expectedDepth && !(record.View.Depth == 0 && record.Request.ToolScope == workerToolScopeNone && parent.meta.Internal == nil) {
			return fmt.Errorf("worker owner depth differs")
		}
		for _, turn := range parent.turns {
			if turn.ID == record.View.ParentTurnID && turn.Number == record.View.ParentTurnNumber {
				return nil
			}
		}
		return fmt.Errorf("worker owner turn differs")
	}()
	parent.mu.Unlock()
	if ownerErr != nil {
		return ownerErr
	}
	// A finished memory or optimization job is its record; its child, when one
	// was written, is not read to prove it (internal_sessions.go).
	if serviceWorkerRequest(record.Request) && workerTerminal(record.View.State) {
		return validateStandaloneWorkerRecord(record)
	}
	return s.proveWorkerChild(record, metaAgentOwner(parent.meta))
}

// proveWorkerChild compares a job with its child session. A child that does
// not exist (kept in memory while the debug port was closed, or removed)
// leaves the record as the result; one that exists must agree with it.
func (s *Service) proveWorkerChild(record workerRecord, owner AgentOwner) error {
	child, err := s.lookup(record.View.Child.SessionID)
	if errorCode(err) == "not_found" {
		return validateStandaloneWorkerRecord(record)
	}
	if err != nil {
		return err
	}
	if metaAgentOwner(child.meta) == owner {
		// Recover here, outside runtime worker/admission locks. The common
		// workerChildView path must not acquire a nested lifecycle read lock.
		s.load(child)
	}
	childView, childTerminal, err := s.workerChildView(record)
	if err != nil {
		return err
	}
	if workerTerminal(record.View.State) && (record.View.State == "completed" || record.View.State == "incomplete" || record.View.Child.TurnID != "") &&
		(!childTerminal || !childView.Result.Durable || childView.Child.TurnID != record.View.Child.TurnID || childView.Child.CallID != record.View.Child.CallID) {
		return fmt.Errorf("worker terminal child binding differs")
	}
	return nil
}

// checkpointWorkerEvidence reads the child of a checkpoint's worker when one
// was written and requires it to agree with the job record, so a damaged
// child disables the checkpoint. Without a child the
// record alone is the evidence.
func (s *Service) checkpointWorkerEvidence(parentID, jobID string) error {
	s.workers.mu.Lock()
	entry := s.workers.jobs[jobID]
	var record workerRecord
	if entry != nil {
		record = entry.record
	}
	s.workers.mu.Unlock()
	if entry == nil || record.View.ParentSessionID != parentID {
		return fmt.Errorf("worker is unavailable")
	}
	owner, err := s.SessionOwner(parentID)
	if err != nil {
		return err
	}
	if err := s.proveWorkerChild(record, owner); err != nil {
		return err
	}
	view, terminal, err := s.workerChildView(record)
	if err != nil {
		return err
	}
	if terminal && (view.Result.Output != record.View.Result.Output || view.Result.OutputTruncated != record.View.Result.OutputTruncated) {
		return fmt.Errorf("worker child output differs from its job record")
	}
	return nil
}

// workerJobRemoved reports a job of which no record exists in a readable
// journal, as after its record was retired. A checkpoint built on it then
// stands on its own sealed evidence.
func (s *Service) workerJobRemoved(parentID, jobID string) bool {
	s.workers.mu.Lock()
	defer s.workers.mu.Unlock()
	_, unread := s.workers.unread[parentID]
	return !unread && !s.workers.recoveryUnavailable && !s.workers.recoveryBlocked[parentID] && s.workers.jobs[jobID] == nil &&
		s.workers.identities[jobID] == 0 && !s.workers.invalid[jobID]
}

// Called with workers.mu held. An unreadable record may hold a request of its
// own turn, so that turn starts no more jobs. A turn of this run has no records
// from before.
func (s *Service) workerRecoveryAdmissionErrorLocked(parentID string, accepted time.Time) error {
	if (s.workers.recoveryUnavailable || s.workers.recoveryBlocked[parentID]) && !accepted.After(s.startedAt) {
		return &Error{Code: "storage", Detail: "the records of this turn's earlier jobs are damaged; it starts no more jobs to avoid repeating one. Send a new message to continue"}
	}
	return nil
}

func (s *Service) skipUnavailableWorkerCheckpoint(parentID, jobID, checkpointID string) bool {
	s.workers.mu.Lock()
	unavailable := (s.workers.recoveryUnavailable || s.workers.recoveryBlocked[parentID]) && s.workers.jobs[jobID] == nil
	s.workers.mu.Unlock()
	if unavailable {
		log.Printf("Worker recovery: context checkpoint %q in session %q is inactive because worker %q is unavailable; retaining original history", checkpointID, parentID, jobID)
	}
	return unavailable
}
