// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

const memoryRecallPhase = "memory"

// showMemoryRecall publishes only a blocking recall's live status. Recording
// after a completed turn does not own the next turn's status. The queue mirror
// may temporarily replace this phase and must be stopped before this cleanup.
func (s *Service) showMemoryRecall(scope CallScope) func() {
	conv, err := s.lookup(scope.SessionID)
	if err != nil {
		return func() {}
	}
	conv.mu.Lock()
	run := conv.active
	conv.mu.Unlock()
	if run == nil || run.id != scope.TurnID {
		return func() {}
	}
	previous, shown := "", false
	s.updateLive(conv, run, func(live *LiveState) {
		if !live.Stopping {
			previous, shown = live.Phase, true
			live.Phase = memoryRecallPhase
		}
	})
	return func() {
		if shown {
			s.updateLive(conv, run, func(live *LiveState) {
				if !live.Stopping && live.Phase == memoryRecallPhase {
					live.Phase = previous
				}
			})
		}
	}
}
