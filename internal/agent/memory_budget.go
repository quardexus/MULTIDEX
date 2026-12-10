// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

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
