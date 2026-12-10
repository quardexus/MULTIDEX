// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

// automaticContextMayReduce rejects only plans that cannot pass the existing
// post-summary byte-reduction check. The empty checkpoint ID and summary make
// this assembly smaller than any real checkpoint for the same plan. This is
// not a token estimate or permission to remove any additional history.
func automaticContextMayReduce(prior []Turn, current Turn, base *contextCheckpointRecord, plan *contextPlan) bool {
	minimum := &contextCheckpointRecord{View: ContextCheckpointView{
		ThroughTurn:     plan.ThroughTurn,
		Protected:       plan.Protected,
		ExactTurns:      plan.ExactTurns,
		CompactedSteps:  plan.CompactedSteps,
		CompactedInputs: plan.CompactedInputs, InputOwner: plan.InputOwner,
	}}
	before := assembleWorkingContextWithCheckpoint(prior, current, base)
	minimumAfter := assembleWorkingContextWithCheckpoint(prior, current, minimum)
	return nativeTranscriptBytes("", minimumAfter.Messages) < nativeTranscriptBytes("", before.Messages)
}

func (s *Service) inspectAutomaticContextBenefit(plan *contextPlan) (bool, error) {
	parent, err := s.lookup(plan.ParentSessionID)
	if err != nil {
		return false, err
	}
	s.load(parent)
	parent.mu.Lock()
	if !contextOwnerReadyLocked(parent, plan) {
		parent.mu.Unlock()
		return false, &Error{Code: "conflict", Detail: "context optimization base or owner changed before benefit inspection"}
	}
	turns := append([]Turn(nil), parent.turns...)
	base := cloneContextCheckpoint(parent.checkpoint)
	prior, _, err := s.workingTurnsLocked(parent, turns[:len(turns)-1])
	parent.mu.Unlock()
	if err != nil {
		return false, err
	}
	return automaticContextMayReduce(prior, turns[len(turns)-1], base, plan), nil
}
