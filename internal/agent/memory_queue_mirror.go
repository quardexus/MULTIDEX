// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"sync"

	"github.com/quardexus/multidex/internal/inference"
)

// A host recall runs in internal worker sessions while its parent turn blocks
// in WaitMemoryOperation. When the built-in engine's single native slot is
// busy with another conversation, the recall worker's call reports
// inference.ProgressPhaseQueued on the WORKER's live state only, and the
// parent's status would otherwise keep reporting memory work during the wait.
// The queue mirror carries that one fact to the waiting parent turn: its
// live phase is "queued" while at least one of the recall's workers waits for
// the engine, and returns to what it was once none does.

// workerParentKey names the parent step that owns a worker job.
type workerParentKey struct{ session, turn, step string }

type queueMirror struct {
	mu       sync.Mutex
	closed   bool
	waiting  map[string]bool // worker session ids whose call is queued
	mirrored bool            // the parent's live phase currently shows queued
	previous string          // the parent phase the mirrored queued replaced
}

type queueMirrorRegistry struct {
	mu      sync.Mutex
	mirrors map[workerParentKey]*queueMirror
}

// mirrorWorkerQueue shows the queued phase of the worker jobs owned by scope
// on the scope's active parent turn until the returned stop runs. Stop is
// idempotent and restores the parent's previous phase if the mirror still
// holds it; worker reports after stop are ignored.
func (s *Service) mirrorWorkerQueue(scope CallScope) func() {
	key := workerParentKey{scope.SessionID, scope.TurnID, scope.StepID}
	mirror := &queueMirror{waiting: map[string]bool{}}
	s.queueMirrors.mu.Lock()
	if s.queueMirrors.mirrors == nil {
		s.queueMirrors.mirrors = map[workerParentKey]*queueMirror{}
	}
	s.queueMirrors.mirrors[key] = mirror
	s.queueMirrors.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.queueMirrors.mu.Lock()
			if s.queueMirrors.mirrors[key] == mirror {
				delete(s.queueMirrors.mirrors, key)
			}
			s.queueMirrors.mu.Unlock()
			mirror.mu.Lock()
			defer mirror.mu.Unlock()
			mirror.closed = true
			s.applyQueueMirrorLocked(key, mirror, false)
		})
	}
}

// relayWorkerQueue records whether a worker session's provider call waits
// for the engine (queued) or not (dispatched, finished or failed).
func (s *Service) relayWorkerQueue(key workerParentKey, workerSessionID string, queued bool) {
	s.queueMirrors.mu.Lock()
	mirror := s.queueMirrors.mirrors[key]
	s.queueMirrors.mu.Unlock()
	if mirror == nil {
		return
	}
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	if mirror.closed {
		return
	}
	if queued {
		mirror.waiting[workerSessionID] = true
	} else {
		delete(mirror.waiting, workerSessionID)
	}
	s.applyQueueMirrorLocked(key, mirror, len(mirror.waiting) > 0)
}

// applyQueueMirrorLocked moves the parent's live phase to match queued. It
// only ever touches the parent turn named by key while that turn is active.
func (s *Service) applyQueueMirrorLocked(key workerParentKey, mirror *queueMirror, queued bool) {
	if queued == mirror.mirrored {
		return
	}
	applied := false
	if conv, err := s.lookup(key.session); err == nil {
		conv.mu.Lock()
		run := conv.active
		conv.mu.Unlock()
		applied = run != nil && run.id == key.turn && s.updateLive(conv, run, func(live *LiveState) {
			if queued {
				mirror.previous, mirror.mirrored = live.Phase, true
				live.Phase = inference.ProgressPhaseQueued
				return
			}
			if live.Phase == inference.ProgressPhaseQueued {
				live.Phase = mirror.previous
			}
			mirror.previous, mirror.mirrored = "", false
		})
	}
	if !applied && !queued {
		// The parent turn is gone; its successor starts from a fresh live state.
		mirror.previous, mirror.mirrored = "", false
	}
}

// updateLive publishes a change to the active turn's in-memory live state
// only. It advances the conversation revision so observers refetch, but not
// the turn's own revision: no turn field awaits persistence, so the turn stays
// durable. That matters while a host recall runs — each recall stage re-checks
// that its owner turn is durable (memoryAutomaticOwnerLocked) and would reject
// an owner whose revision a live-only change had advanced.
func (s *Service) updateLive(conv *conversation, run *activeTurn, change func(*LiveState)) bool {
	conv.mu.Lock()
	if conv.active != run {
		conv.mu.Unlock()
		return false
	}
	change(&conv.live)
	conv.revision++
	event := Event{SessionID: conv.meta.ID, TurnID: run.id, Revision: conv.revision}
	conv.mu.Unlock()
	s.publish(event)
	return true
}
