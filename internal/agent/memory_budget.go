// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"reflect"
	"time"
)

const automaticMemoryRecallBudget = time.Minute

// Memory has its own durable operation result and retry identity. A hidden
// worker must not inherit the interactive conversation's hour-long quota wait.
// Explicit saves report the quota as a failure too; they never claim a commit.
func (s *Service) memoryWorkerConversation(conv *conversation) bool {
	conv.mu.Lock()
	internal, id := conv.meta.Internal, conv.meta.ID
	if internal == nil || internal.Kind != "worker" {
		conv.mu.Unlock()
		return false
	}
	jobID, owner := internal.JobID, internal.ParentSessionID
	conv.mu.Unlock()
	s.ensureWorkerLedgers(owner)
	s.workers.mu.Lock()
	defer s.workers.mu.Unlock()
	entry := s.workers.jobs[jobID]
	return entry != nil && entry.record.View.Child.SessionID == id && entry.record.Request.ToolScope == workerToolScopeNone &&
		(entry.record.Request.Purpose == memoryRecordPurpose || entry.record.Request.Purpose == memoryRecallPurpose)
}

// End only the timed-out automatic lookup. The exact worker request IDs also
// cover a child admitted just before cancellation but not yet in View.Jobs.
func (s *Service) cancelTimedOutMemoryRecall(sessionID, operationID string) {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	parent, err := s.lookup(sessionID)
	if err != nil || s.isClosed() {
		return
	}
	parent.writes.Lock()
	s.memory.mu.Lock()
	record, ok := s.memory.operations[operationID]
	cancelled := false
	if ok && record.View.SessionID == sessionID && record.View.Kind == "recall" && record.View.Trigger != memoryOperationExplicit && !memoryOperationTerminal(record.View.State) {
		now := time.Now().UTC()
		// Publication wins a race with the deadline; a durable receipt is
		// never rewritten as cancellation or committed for a second time.
		if record.View.State == "committing" && record.Prepared != nil {
			if store, storeErr := s.memory.storeForSessionLocked(sessionID); storeErr == nil {
				if receipt, found, resolveErr := store.ResolveCommit(record.Prepared.Commit); resolveErr == nil && found {
					record.View.State, record.View.Commit, record.View.Recall, record.View.FinishedAt = "completed", &receipt, cloneMemoryRecall(record.Prepared.Recall), &now
				}
			}
		}
		if record.View.State != "completed" {
			record.View.State, record.View.Error, record.View.FinishedAt = "cancelled", "automatic memory lookup exceeded its time budget; the conversation continues without new memory evidence", &now
			cancelled = true
		}
		if err := s.memory.disk.saveOperation(record); err != nil {
			record.View.Durable = false
			record.View.Error += "; saving operation result: " + err.Error()
		}
		s.memory.operations[operationID] = record
		s.memory.signalLocked(operationID)
	}
	s.memory.mu.Unlock()
	parent.writes.Unlock()
	if cancelled {
		for _, view := range s.stopCancelledMemoryWorkers([]MemoryOperationView{record.View}, "memory_recall_timeout") {
			s.publishWorker(view)
		}
	}
	if ok {
		s.publishMemoryOperation(record.View)
	}
}

// The host checkpoint already retains this turn's exact recalled evidence.
// Reuse it only while the goal, preference epoch and published notes agree.
// A different goal, newly saved notes or a fresh turn still needs a lookup.
func (s *Service) reusableMemoryRecall(sessionID string, turn Turn, evidence []MemoryContextEvidence) bool {
	if len(evidence) == 0 || !s.memoryAutosearchEnabled() {
		return false
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	if !s.memory.initialized {
		return false
	}
	store, err := s.memory.storeForSessionLocked(sessionID)
	if err != nil {
		return false
	}
	snapshot, err := store.Snapshot(sessionID)
	if err != nil {
		return false
	}
	for _, item := range evidence {
		record, ok := s.memory.operations[item.OperationID]
		if !ok || record.View.SessionID != sessionID || record.View.ParentTurnID != turn.ID || record.View.Kind != "recall" ||
			record.View.State != "completed" || !record.View.Durable || record.View.EnableEpoch != s.memory.epoch || record.View.Commit == nil ||
			!record.View.Commit.Durable || record.View.Commit.GlobalRevision != snapshot.GlobalRevision || record.View.Recall == nil ||
			record.Request.Objective != boundedMemoryObjective(turn.Text) || record.View.Recall.Text != item.Text || item.TextSHA256 != memoryHash([]byte(item.Text)) ||
			!reflect.DeepEqual(record.View.Recall.Sources, item.Sources) {
			continue
		}
		// Another controller can advance the durable preference epoch while
		// this runtime still caches the old value. Reuse obeys the same disk
		// preference fence as new work, but not its pre-commit base revision:
		// a completed recall has already advanced its dialog/cache revision.
		if err := s.memory.preferenceFenceLocked(record); err != nil {
			continue
		}
		return true
	}
	return false
}

func (s *Service) automaticMemoryRecallContext(parent context.Context) (context.Context, context.CancelFunc) {
	budget := automaticMemoryRecallBudget
	if s.memory.automaticRecallTimeout > 0 {
		budget = s.memory.automaticRecallTimeout
	}
	return context.WithTimeout(parent, budget)
}
