// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

// A handle belongs to a single native inference call, not merely to a Multidex
// turn (which can contain several provider calls). handle is read under conv.mu;
// delivery and the confirmed cursor additions are serialized by nativeSteerMu.
type nativeSteeringCall struct {
	ctx       context.Context
	route     FallbackRoute
	handle    inference.NativeSteerer
	uncertain bool
	failure   error
}

func (s *Service) setNativeSteerer(conv *conversation, run *activeTurn, scope *nativeSteeringCall, handle inference.NativeSteerer) {
	run.nativeSteerMu.Lock()
	conv.mu.Lock()
	changed := false
	if conv.active == run && (handle != nil || run.nativeSteering == scope) {
		scope.handle = handle
		if handle == nil {
			run.nativeSteering = nil
		} else {
			run.nativeSteering = scope
		}
		changed = true
	}
	conv.mu.Unlock()
	run.nativeSteerMu.Unlock()
	if changed {
		s.publishQueueChange(conv)
		s.wakeMessageQueue(conv)
	}
}

func (s *Service) dispatchNativeSteering(conv *conversation, run *activeTurn, scope *nativeSteeringCall, requestID string) {
	run.nativeSteerMu.Lock()
	changed := s.deliverNativeSteering(conv, run, scope, requestID)
	run.nativeSteerMu.Unlock()
	if changed {
		s.publishQueueChange(conv)
		s.wakeMessageQueue(conv)
	}
}

// The remote RPC is outside the lifetime/write gates. Close can cancel it and
// forbid late writes; the saved claim then recovers as uncertain, never replay.
func (s *Service) deliverNativeSteering(conv *conversation, run *activeTurn, scope *nativeSteeringCall, requestID string) bool {
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return false
	}
	conv.queueWrites.Lock()
	conv.mu.Lock()
	if conv.active != run || run.nativeSteering != scope || scope.handle == nil || conv.live.Stopping || conv.storageError != "" {
		conv.mu.Unlock()
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		return false
	}
	q := cloneMessageQueue(conv.queue)
	turn := conv.turns[len(conv.turns)-1]
	handle := scope.handle
	conv.mu.Unlock()
	index := queuedMessageIndex(q, requestID)
	if index < 0 || q.Items[index].State != "steering" || q.Items[index].TurnID != run.id {
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		return false
	}
	item := q.Items[index]
	if !taskInstructionsMatch(turn, item.Request.Instructions) || item.Request.Provider != scope.route.Provider || item.Request.Model != scope.route.Model ||
		item.SteeringFallback != (turn.FallbackSwitch != nil) {
		// Force belongs to the call's selected route phase. A fallback that
		// wins before dispatch leaves the complete original request in FIFO.
		q.Items[index].State, q.Items[index].TurnID = "queued", ""
		err := s.saveMessageQueue(conv, q)
		conv.queueWrites.Unlock()
		s.admissions.RUnlock()
		return err == nil
	}
	var adjustment *EffortAdjustment
	if item.Request.Effort != scope.route.Effort {
		adjustment = &EffortAdjustment{Requested: item.Request.Effort, Applied: scope.route.Effort,
			Reason: activeTurnEffortLocked, Provider: scope.route.Provider}
	}
	var input []inference.Message
	cleanup := func() {}
	var prepErr error
	if len(turn.Steering) >= maxQueuedMessages {
		prepErr = fmt.Errorf("this turn already accepted 32 follow-up messages")
	} else {
		input = []inference.Message{turnUserMessage(Turn{Text: item.Request.Text, Attachments: item.Files})}
		if plan := taskPlanForRun(conv, run, turn.Mode); plan != nil && plan.Active {
			// Host context accompanies the new input, but is not a user message
			// in the queue/SteeringInput journal and must never be replayed as one.
			input = append([]inference.Message{plan.Reminder}, input...)
		}
		input, cleanup, prepErr = s.materializeAttachmentContext(scope.ctx, conv.meta.ID, executionRoute(turn).Provider, turn.Mode,
			input)
	}
	defer cleanup()
	if prepErr != nil {
		q.Items[index].State = "failed"
		q.Items[index].Error, _ = clipUTF8(prepErr.Error(), 1024)
	} else {
		q.Items[index].State = "steer_dispatching"
	}
	err := s.saveMessageQueue(conv, q)
	conv.queueWrites.Unlock()
	s.admissions.RUnlock()
	if err != nil {
		return false
	}
	if prepErr != nil {
		return true
	}

	timeout := 30 * time.Second
	if policy, ok := handle.(inference.NativeSteeringTimeout); ok && policy.SteerTimeout() >= 0 {
		timeout = policy.SteerTimeout()
	}
	ctx, cancel := context.WithCancel(scope.ctx)
	if timeout > 0 {
		cancel()
		ctx, cancel = context.WithTimeout(scope.ctx, timeout)
	}
	err = callNativeSteerer(ctx, handle, input)
	cancel()
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return false
	}
	conv.queueWrites.Lock()
	defer conv.queueWrites.Unlock()
	conv.mu.Lock()
	q = cloneMessageQueue(conv.queue)
	conv.mu.Unlock()
	index = queuedMessageIndex(q, requestID)
	if index < 0 || q.Items[index].State != "steer_dispatching" {
		// No public action can clear this claim. Retain a conservative cursor
		// if malformed external state nevertheless removed its receipt slot.
		scope.uncertain = true
		return false
	}
	current := &q.Items[index]
	switch {
	case err == nil:
		if err = s.commitNativeSteeringInput(conv, run, item, adjustment); err == nil {
			current.EffortAdjustment = cloneEffortAdjustment(adjustment)
			finishQueuedMessage(current, "accepted", run.id)
		} else {
			scope.failure, scope.uncertain = err, true
			current.State, current.DeliveryUncertain = "failed", true
			current.Error = "Native input was accepted, but its local history could not be saved: " + err.Error()
		}
	case errors.Is(err, inference.ErrNativeSteerUnavailable):
		// The provider proves non-delivery; normal FIFO admission is safe.
		current.State, current.TurnID, current.Error = "queued", "", ""
		if err != inference.ErrNativeSteerUnavailable {
			current.Error = err.Error() + "; the message remains queued for the next turn"
		}
	default:
		scope.uncertain = true
		current.State, current.DeliveryUncertain = "failed", true
		current.Error = "Native message delivery could not be confirmed; it was not sent again: " + err.Error()
	}
	current.Error, _ = clipUTF8(current.Error, 1024)
	_ = s.saveMessageQueue(conv, q)
	// Even if this write fails, the durable turn proves acceptance or the old
	// native claim forbids replay. A successful turn write still must refresh UI.
	return true
}

func queuedMessageIndex(q messageQueue, requestID string) int {
	for i := range q.Items {
		if q.Items[i].Request.RequestID == requestID {
			return i
		}
	}
	return -1
}

func callNativeSteerer(ctx context.Context, handle inference.NativeSteerer, messages []inference.Message) (err error) {
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("%w: adapter panic: %v", inference.ErrNativeSteerUncertain, failure)
		}
	}()
	return handle.Steer(ctx, messages)
}

// Streaming callbacks may update Draft while the disk write runs. Install only
// the new input before the write and advance durability afterwards, never replace
// the complete turn with a stale copy and lose simultaneously streamed text.
func (s *Service) commitNativeSteeringInput(conv *conversation, run *activeTurn, item queuedMessage, adjustment *EffortAdjustment) error {
	conv.writes.Lock()
	defer conv.writes.Unlock()
	conv.mu.Lock()
	if conv.active != run {
		conv.mu.Unlock()
		return &Error{Code: "storage", Detail: "active native turn ended before its input receipt"}
	}
	turn := conv.turns[len(conv.turns)-1]
	turn.Steering = append(cloneSteering(turn.Steering, false), SteeringInput{RequestID: item.Request.RequestID,
		Instructions: cloneTaskInstructionInput(item.Request.Instructions),
		Text:         item.Request.Text, Attachments: append([]Attachment(nil), item.Files...), AfterStep: len(turn.Steps), AcceptedAt: time.Now().UTC(),
		Route:            &FallbackRoute{Provider: item.Request.Provider, Model: item.Request.Model, Effort: item.Request.Effort},
		EffortAdjustment: cloneEffortAdjustment(adjustment)})
	conv.revision++
	turn.Revision = conv.revision
	conv.turns[len(conv.turns)-1] = turn
	conv.mu.Unlock()
	err := s.store.save(conv.meta.ID, turn)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if err != nil {
		// Retain the confirmed remote facts for the final write/retry. Public
		// projections withhold adjustments until this receipt becomes durable.
		conv.storageError, run.cause = err.Error(), "storage_error"
		run.cancel()
		return &Error{Code: "storage", Detail: err.Error()}
	}
	conv.durable = turn.Revision
	return nil
}
