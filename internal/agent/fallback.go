// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent/subagents"
	"github.com/quardexus/multidex/internal/inference"
)

// FallbackRoute is one explicitly authorized alternative for an accepted turn.
// Empty model/effort retain that provider's defaults, never the primary route's.
type FallbackRoute struct {
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
}

// FallbackSwitch is an immutable, durable, single-use execution decision. The
// turn's original route remains its admission/idempotency identity.
type FallbackSwitch struct {
	From      FallbackRoute `json:"from"`
	To        FallbackRoute `json:"to"`
	Cause     string        `json:"cause"`
	Error     string        `json:"error,omitempty"`
	CallID    string        `json:"call_id,omitempty"`
	AfterStep int           `json:"after_step"`
	CreatedAt time.Time     `json:"created_at"`
}

func ValidateFallbackRoute(route *FallbackRoute) error {
	if route == nil {
		return nil
	}
	for _, value := range []string{route.Provider, route.Model, route.Effort} {
		if !utf8.ValidString(value) || value != strings.TrimSpace(value) || len(value) > 256 {
			return &Error{Code: "invalid", Detail: "fallback requires bounded provider/model/effort without surrounding whitespace"}
		}
	}
	kind, id, ok := strings.Cut(route.Provider, ":")
	if !ok || id == "" || (kind != "api" && kind != "local" && kind != "builtin" && kind != "cli") || len(route.Effort) > 32 {
		return &Error{Code: "invalid", Detail: "fallback requires a provider and an effort of at most 32 bytes"}
	}
	if _, err := subagents.ResolveMode("", route.Provider); err != nil {
		return &Error{Code: "invalid", Detail: err.Error()}
	}
	return nil
}

func cloneFallback(route *FallbackRoute) *FallbackRoute {
	if route == nil {
		return nil
	}
	copy := *route
	return &copy
}
func cloneFallbackSwitch(value *FallbackSwitch) *FallbackSwitch {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
func admittedRoute(turn Turn) FallbackRoute {
	return FallbackRoute{turn.Provider, turn.Model, turn.Effort}
}
func executionRoute(turn Turn) FallbackRoute {
	route := admittedRoute(turn)
	if turn.FallbackSwitch != nil {
		route = turn.FallbackSwitch.To
	}
	if turn.ExecutionEffort != nil {
		route.Effort = *turn.ExecutionEffort
	}
	return route
}
func executionTurn(turn Turn) Turn {
	route := executionRoute(turn)
	turn.Provider, turn.Model, turn.Effort = route.Provider, route.Model, route.Effort
	if turn.FallbackSwitch != nil {
		mode, _ := subagents.ResolveMode("", route.Provider)
		turn.AgentMode = string(mode)
	}
	return turn
}
func fallbackCause(err error) string {
	var classified *Error
	if errors.As(err, &classified) {
		return classified.Code
	}
	if inference.CLIQuotaFromError(err) != nil {
		return "provider_quota"
	}
	if inference.IsProviderRetryExhaustion(err) {
		return "provider_unavailable"
	}
	if inference.BuiltinUnavailableFromError(err) != nil {
		return builtinUnavailableCause
	}
	return "provider_error"
}

// builtinUnavailableCause marks a built-in model call refused or ended because
// the Multidex engine page was not connected; the chat shows it translated.
// Nothing was sent to another endpoint, and the turn can be sent again once
// the engine runs with the model loaded.
const builtinUnavailableCause = "builtin_unavailable"

func newFallbackSwitch(turn Turn, err error) *FallbackSwitch {
	detail, _ := clipUTF8(err.Error(), 2048)
	return &FallbackSwitch{From: admittedRoute(turn), To: *turn.Fallback, Cause: fallbackCause(err), Error: detail,
		CallID: turn.CompletionID, AfterStep: len(turn.Steps), CreatedAt: time.Now().UTC()}
}
func validateFallbackTurn(turn Turn) error {
	if err := ValidateFallbackRoute(turn.Fallback); err != nil {
		return err
	}
	if value := turn.FallbackSwitch; value != nil {
		if turn.Fallback == nil || value.From != admittedRoute(turn) || value.To != *turn.Fallback || value.AfterStep < 0 || value.AfterStep > len(turn.Steps) || value.CreatedAt.IsZero() || value.Cause == "" || len(value.Error) > 2048 {
			return fmt.Errorf("invalid fallback execution record")
		}
	}
	return nil
}

func fallbackErrorBlocked(err error) bool {
	var failure *Error
	if errors.As(err, &failure) {
		switch failure.Code {
		case "storage", "storage_error", "tool_journal", "tool_uncertain", "closed", "user_stop":
			return true
		}
	}
	return false
}

// A fallback resumes known work; it never resolves an uncertain side effect by
// asking another model to execute the original task again.
func safeFallbackTurn(turn Turn) bool {
	if waitingQuestions(turn) {
		return false
	}
	for _, step := range turn.Steps {
		if step.Receipt == nil || step.State == "dispatch_intent" || step.State == "uncertain" || step.Receipt.MayHaveExecuted && !step.Receipt.OK {
			return false
		}
	}
	return true
}

const fallbackContextNote = "[Multidex fallback continuation] The primary route failed. Continue the same accepted task using the durable tool receipts above. Those actions have already finished: do not repeat completed actions or reconstruct missing results by executing them again. Uncommitted output from the failed call is not a completed answer. Tool, authorization and recovery budgets are unchanged."

// switchFallback is the only route-switch writer. It commits before another
// inference call, shares Stop's gates, and never makes a second accepted turn.
func (s *Service) switchFallback(ctx context.Context, conv *conversation, run *activeTurn, result inference.Result, failure error) (Turn, []inference.Message, bool, error) {
	if failure == nil || fallbackErrorBlocked(failure) || ctx.Err() != nil {
		return Turn{}, nil, false, failure
	}
	conv.mu.Lock()
	current := conv.turns[len(conv.turns)-1]
	eligible := conv.active == run && !conv.live.Stopping && conv.storageError == "" && run.cause == "" && current.Fallback != nil && current.FallbackSwitch == nil && safeFallbackTurn(current) && !nativeInputUncertain(conv.queue, current.ID)
	dispatched := run.fallbackDispatched
	var files []Attachment
	for _, previous := range conv.turns {
		files = append(files, turnAttachments(previous)...)
	}
	conv.mu.Unlock()
	if !eligible {
		return Turn{}, nil, false, failure
	}
	// CLI agents may execute native actions outside the host tool journal. An
	// ambiguous process/delivery failure cannot be made safe by changing models.
	if strings.HasPrefix(current.Provider, "cli:") && dispatched {
		quota := inference.CLIQuotaFromError(failure)
		proven := quota != nil && quota.RetryMode != "" && (run.quotaNative != nil || !s.nativeEnabled() && quota.RetryMode == "unsubmitted")
		proven = proven || inference.IsProviderRetryExhaustion(failure)
		if !proven && (result.Native == nil || !result.Native.FailureSettled && (!result.Native.ExitedCleanly || run.fallbackInferenceFailed)) {
			return Turn{}, nil, false, failure
		}
	}
	route := *current.Fallback
	if err := s.validateEffort(ctx, route.Provider, route.Model, route.Effort); err != nil {
		return Turn{}, nil, false, &Error{Code: "fallback_unavailable", Detail: err.Error()}
	}
	if err := s.validateAttachments(ctx, route.Provider, route.Model, current.Mode, files); err != nil {
		return Turn{}, nil, false, &Error{Code: "fallback_unavailable", Detail: err.Error()}
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() || ctx.Err() != nil {
		return Turn{}, nil, false, context.Canceled
	}
	conv.writes.Lock()
	defer conv.writes.Unlock()
	conv.mu.Lock()
	current = conv.turns[len(conv.turns)-1]
	if conv.active != run || conv.live.Stopping || run.cause != "" || conv.storageError != "" || current.FallbackSwitch != nil || !reflect.DeepEqual(current.Fallback, &route) || !safeFallbackTurn(current) || nativeInputUncertain(conv.queue, current.ID) || ctx.Err() != nil {
		conv.mu.Unlock()
		return Turn{}, nil, false, failure
	}
	prior, historyRevision, historyErr := s.workingTurnsLocked(conv, conv.turns[:len(conv.turns)-1])
	if historyErr != nil {
		conv.mu.Unlock()
		return Turn{}, nil, false, failure
	}
	working := attachEditTargetContext(assembleWorkingContextWithCheckpoint(prior, current, conv.checkpoint), conv.meta.EditTarget)
	working.Assembly.WorkingHistory = historyRevision
	current.Context = &working.Assembly
	current.FallbackSwitch = newFallbackSwitch(current, failure)
	current.ExecutionEffort = nil // The explicitly selected fallback owns its effort.
	current.Draft, current.PendingReply = "", ""
	current.DraftTruncated, current.PendingReplyTruncated = false, false
	finalizeQuotaTurn(&current, "fallback")
	current.Revision = conv.revision + 1
	conv.mu.Unlock()
	// Retire the primary pending binding before publishing a different route.
	// Its input was consumed by that failed call, never by the new model.
	if kind := nativeKindFor(current.Provider); kind != "" && s.nativeEnabled() {
		slot := s.nativeSlot(conv, kind)
		slot.mu.Lock()
		if binding := slot.latest(); binding != nil && binding.PendingTurnID == current.ID {
			retired := cloneNativeBinding(*binding)
			retired.State, retired.PendingTurnID = nativeStateSuspect, ""
			if err := s.saveNativeSlotAdmitted(conv.meta.ID, slot, &retired); err != nil {
				slot.mu.Unlock()
				return Turn{}, nil, false, &Error{Code: "storage", Detail: err.Error()}
			}
		}
		slot.mu.Unlock()
	}
	if err := s.store.save(conv.meta.ID, current); err != nil {
		conv.mu.Lock()
		conv.storageError, run.cause = err.Error(), "storage_error"
		run.cancel()
		conv.mu.Unlock()
		return Turn{}, nil, false, &Error{Code: "storage", Detail: err.Error()}
	}
	conv.mu.Lock()
	conv.turns[len(conv.turns)-1] = current
	conv.revision, conv.durable, conv.live = current.Revision, current.Revision, LiveState{}
	run.native, run.quotaNative, run.quotaResume = nil, nil, nil
	run.nativeStart, run.fallbackBootstrap = working.CurrentIndex, true
	run.fallbackResumeLoop = run.quotaLoop
	run.generationRecovery = nil
	run.steeringClosed = false
	conv.mu.Unlock()
	// Publication is done by run after releasing the write/lifetime gates.
	return current, append(working.Messages, inference.Message{Role: "user", Content: fallbackContextNote}), true, nil
}

func fallbackAttemptFailure(result inference.Result, err error) error {
	if err != nil {
		return err
	}
	if incompleteFinish(result.FinishReason) {
		return &Error{Code: "incomplete_response", Detail: "primary response stopped: " + result.FinishReason}
	}
	if strings.TrimSpace(result.Text) == "" {
		return &Error{Code: "empty_response", Detail: "primary route returned no answer"}
	}
	return nil
}
