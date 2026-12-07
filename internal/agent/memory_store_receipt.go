// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

// ResolveCommit performs read-only lost-reply reconciliation. It never creates
// or republishes a generation.
func (s *MemoryStore) ResolveCommit(input MemoryCommitRequest) (MemoryCommitReceipt, bool, error) {
	request, mutationHash, err := normalizeMemoryCommit(input)
	if err != nil {
		return MemoryCommitReceipt{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	active, err := s.loadActive()
	if err != nil {
		return MemoryCommitReceipt{}, false, err
	}
	existing, ok := active.state.Requests[memoryRequestKey(request.DialogID, request.RequestID)]
	if !ok {
		return MemoryCommitReceipt{}, false, nil
	}
	if existing.InputSHA256 != request.InputSHA256 || existing.MutationSHA256 != mutationHash {
		return MemoryCommitReceipt{}, false, memoryError("conflict", "memory request_id belongs to different input or changes")
	}
	manifestSHA, err := publishedManifestSHA(active, existing.Generation)
	if err != nil {
		return MemoryCommitReceipt{}, false, err
	}
	return memoryReceipt(existing, request.RequestID, true, manifestSHA), true, nil
}
