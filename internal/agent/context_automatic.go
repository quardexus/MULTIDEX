// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

type contextInspector interface {
	InspectContext(context.Context, inference.Request) (inference.ContextInspection, error)
}

type automaticContextAttemptKey struct{}

type contextPressure struct {
	inspection inference.ContextInspection
}

func (*contextPressure) Error() string { return "working context needs automatic optimization" }

func contextCheckpointID(assembly *ContextAssembly) string {
	if assembly == nil || assembly.Checkpoint == nil {
		return ""
	}
	return assembly.Checkpoint.ID
}

func usableContextInspection(value inference.ContextInspection) bool {
	if value.Capacity == nil || value.Capacity.ContextWindow == nil || value.InputTokens == nil || value.InputTokens.Tokens < 0 {
		return false
	}
	window := value.Capacity.ContextWindow
	if window.Tokens <= 0 || window.Relation != "exact" || window.Precision != "reported" && window.Precision != "configured" {
		return false
	}
	now := time.Now().UnixMilli()
	return (window.ObservedAtUnixMS == nil || *window.ObservedAtUnixMS <= now) &&
		(window.ValidUntilUnixMS == nil || now < *window.ValidUntilUnixMS)
}

// Leave at least one fifth of the observed window for the next response and
// tool result. A larger configured output cap increases that reserve up to a
// quarter; this is planning headroom, not a fabricated model token limit.
func contextReserve(value inference.ContextInspection) int64 {
	window := value.Capacity.ContextWindow.Tokens
	reserve := max(int64(1), window/5)
	if output := value.Capacity.OutputCap; output != nil && output.Tokens > 0 {
		reserve = max(reserve, min(output.Tokens, window/4))
	}
	return reserve
}

func contextIsPressured(value inference.ContextInspection) bool {
	return usableContextInspection(value) && value.InputTokens.Tokens >= value.Capacity.ContextWindow.Tokens-contextReserve(value)
}

func exactContextOverflow(value inference.ContextInspection) bool {
	return usableContextInspection(value) && provenContextInput(value) &&
		value.InputTokens.Tokens >= value.Capacity.ContextWindow.Tokens
}

func exactContextPressure(value inference.ContextInspection) bool {
	return contextIsPressured(value) && provenContextInput(value)
}

// A reported lower bound can prove overflow/pressure, never that a request
// fits. Provider estimates remain useful only for proactive maintenance.
func provenContextInput(value inference.ContextInspection) bool {
	return value.InputTokens != nil && value.InputTokens.Precision == "reported" &&
		(value.InputTokens.Relation == "exact" || value.InputTokens.Relation == "lower_bound")
}

// inspectGeneration runs after assembly of the actual system/activity/memory
// request. It never dispatches inference. Estimated occupancy can trigger early
// maintenance; a reported exact count or lower bound can prove it does not fit.
func (s *Service) inspectGeneration(ctx context.Context, turn Turn, request inference.Request, internalWorker bool) (inference.Result, error) {
	if err := ctx.Err(); err != nil {
		return inference.Result{}, err
	}
	inspector, ok := s.deps.Completer.(contextInspector)
	if !ok || !ownAgentTurn(turn) {
		return inference.Result{}, nil
	}
	inspection, err := inspector.InspectContext(ctx, request)
	result := inference.Result{Capacity: inspection.Capacity.Clone()}
	if cancelled := ctx.Err(); cancelled != nil {
		return result, cancelled
	}
	if err != nil {
		return result, err
	}
	if !internalWorker && hasAutomaticMemory(turn.Mode) && ctx.Value(automaticContextAttemptKey{}) == nil && contextIsPressured(inspection) {
		return result, &contextPressure{inspection: inspection}
	}
	if exactContextOverflow(inspection) {
		return result, &inference.ContextWindowError{InputTokens: inspection.InputTokens.Tokens, InputRelation: inspection.InputTokens.Relation, ContextWindow: inspection.Capacity.ContextWindow.Tokens}
	}
	// An optimization attempt can fail, leave history unchanged, or produce a
	// checkpoint that still does not leave room for the next response and tool
	// result. Recheck the actual assembled request before dispatching that retry.
	// A reported exact count or lower bound can enforce this reserve; an
	// estimate cannot. Keep the relation visible in the diagnostic.
	if !internalWorker && hasAutomaticMemory(turn.Mode) && ctx.Value(automaticContextAttemptKey{}) != nil && exactContextPressure(inspection) {
		comparison := "="
		if inspection.InputTokens.Relation == "lower_bound" {
			comparison = ">="
		}
		return result, &Error{Code: "context_reserve_exhausted", Detail: fmt.Sprintf(
			"context_reserve_exhausted: input%s%d window=%d reserve=%d; automatic context optimization did not leave enough room for the next response and tool result. No further model call was sent. Conversation history and your current request are preserved. Increase the model's loaded context or continue in a new conversation before retrying",
			comparison, inspection.InputTokens.Tokens, inspection.Capacity.ContextWindow.Tokens, contextReserve(inspection))}
	}
	return result, nil
}

func (s *Service) automaticContextFit(ctx context.Context) func(WorkerRequest) (bool, error) {
	inspector := s.deps.Completer.(contextInspector)
	return func(worker WorkerRequest) (bool, error) {
		packet, _, err := canonicalWorkerPacket(worker)
		if err != nil {
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		inspection, err := inspector.InspectContext(ctx, inference.Request{Provider: worker.Provider, Model: worker.Model,
			Profile: inference.ProfileAgent, System: workerSystem, Messages: []inference.Message{{Role: "user", Content: string(packet)}}})
		if err != nil {
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		// Unknown capacity cannot justify deleting source units. The worker's
		// normal provider preflight remains the final authoritative guard.
		return !usableContextInspection(inspection) || !contextIsPressured(inspection), nil
	}
}

func automaticContextHasEligibleHistory(turns []Turn, scope HistoryScope, checkpoint *contextCheckpointRecord) bool {
	var covered uint64
	if checkpoint != nil {
		covered = checkpoint.View.ThroughTurn
	}
	for _, previous := range turns {
		if previous.Number < scope.ThroughTurn && (previous.Number > covered && exactContextTurn(previous) || checkpointExactTurn(checkpoint, previous.Number)) {
			for _, step := range previous.Steps {
				if pin, ok := contextCompactionRead(turns, previous, step); ok && (pin == nil || checkpoint == nil || pin.TurnNumber > covered || checkpointExactTurn(checkpoint, pin.TurnNumber)) && (checkpoint == nil || !compactedStepPresent(checkpoint.View.CompactedSteps, previous.Number, step.ID)) {
					return true
				}
			}
		}
		// Match the optimization planner: an existing checkpoint, the current
		// turn, its immediate predecessor and unsafe turns cannot be compacted.
		if previous.Number > covered && previous.Number < scope.ThroughTurn && !exactContextTurn(previous) {
			return true
		}
	}
	return false
}

// attemptAutomaticContext uses the same durable optimization and worker path
// as the explicit tool. It runs at a model-call boundary with no in-flight tool
// effect. A host-origin record is never presented as a model decision.
func (s *Service) attemptAutomaticContext(ctx context.Context, conv *conversation, run *activeTurn, turn Turn) (WorkingContext, error) {
	if err := ctx.Err(); err != nil {
		return WorkingContext{}, err
	}
	conv.mu.Lock()
	if conv.active != run || len(conv.turns) == 0 {
		conv.mu.Unlock()
		return WorkingContext{}, context.Canceled
	}
	current := conv.turns[len(conv.turns)-1]
	number := len(current.Steps) + 1
	// Derive the limit from durable maintenance records, not only a caller's
	// local retry flag. Quota/fallback/finalization can re-enter this method.
	seriesExhausted := automaticContextSeriesLength(current.Steps) >= automaticContextSeriesLimit
	// With no eligible prior history, a summary cannot make the assembled
	// request smaller. In particular, do not report a failed context.optimize
	// step merely because its own prompt cannot fit a fresh small-window chat.
	// Keep the exact parent reinspection and reserve guards on the caller's retry.
	hasEligibleHistory := current.Context == nil || automaticContextHasEligibleHistory(conv.turns, current.Context.Scope, conv.checkpoint)
	if !hasEligibleHistory && contextInputOwner(conv.meta) != nil && current.Context != nil {
		var protected []ContextProtectedSpan
		if conv.checkpoint != nil {
			protected = conv.checkpoint.View.Protected
		}
		for _, previous := range conv.turns {
			if contextInputEligible(conv.turns, previous, current, protected) && (conv.checkpoint == nil || !compactedInputPresent(conv.checkpoint.View.CompactedInputs, previous.Number)) {
				hasEligibleHistory = true
				break
			}
		}
	}
	conv.mu.Unlock()
	if !hasEligibleHistory || seriesExhausted {
		return s.refreshContextAfterOptimization(conv, run)
	}
	scope := CallScope{SessionID: conv.meta.ID, TurnID: turn.ID, StepID: fmt.Sprintf("step-%d", number), Mode: turn.Mode}
	request := OptimizationRequest{RequestID: "auto-context-" + turn.ID + "-" + scope.StepID, Provider: turn.Provider, Model: turn.Model}
	raw, _ := json.Marshal(request)
	step := ToolStep{ID: scope.StepID, HostOrigin: true, StartedAt: time.Now().UTC(),
		Reply:   "[Multidex host maintenance: optimize prior context before the next model call.]",
		Request: &ToolRequest{Name: "context.optimize", Args: raw}}
	prepared, prepareErr := s.prepareOptimization(scope, request, s.automaticContextFit(ctx))
	var value ContextOptimizationView
	var optimizeErr error
	if prepareErr == nil {
		prepared.automatic = true
		contract, _ := ToolContractForMode("context.optimize", turn.Mode)
		step.Intent = &ToolIntent{CallID: "local:" + turn.ID + ":" + scope.StepID, Capability: "context.optimize", Args: raw, Contract: contract}
		step.State = "dispatch_intent"
		if err := s.persistToolStep(ctx, conv, run, step, true); err != nil {
			return WorkingContext{}, err
		}
		value, optimizeErr = s.OptimizeContext(ctx, scope, prepared)
	} else {
		optimizeErr = prepareErr
	}
	if err := ctx.Err(); err != nil {
		return WorkingContext{}, err
	}
	receipt := ToolReceipt{OK: optimizeErr == nil}
	if optimizeErr != nil {
		receipt = toolFailure("context_optimization_failed", optimizeErr)
	}
	if step.Intent != nil {
		receipt.CallID = step.Intent.CallID
	}
	if value.State != "" {
		receipt.Result, _ = contextOptimizationReceipt(scope, value)
	}
	step.Receipt, step.State = &receipt, "completed"
	if !receipt.OK {
		step.State = "failed"
	}
	if len(receipt.Result) > 0 {
		step.ResultRef = turn.ID + "/" + scope.StepID
	}
	finished := time.Now().UTC()
	step.FinishedAt = &finished
	if err := s.persistToolStep(ctx, conv, run, step, false); err != nil {
		return WorkingContext{}, err
	}
	working, err := s.refreshContextAfterOptimization(conv, run)
	if err == nil && value.State == "activated" && !value.Replayed {
		working, err = s.recallAfterCompaction(ctx, conv, run, turn, step.ID, working)
	}
	return working, err
}
