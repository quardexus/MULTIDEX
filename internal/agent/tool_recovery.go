// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/quardexus/multidex/internal/inference"
)

func toolReplyFailure(code string, err error) ToolReceipt {
	receipt := toolFailure(code, err)
	if code == "invalid_tool_call" || code == "incomplete_tool_reply" {
		receipt.Error.Hint = toolReplyFormatHint
	}
	return receipt
}

func toolInputFailure(mode, name string, input map[string]interface{}, err error) ToolReceipt {
	receipt := toolFailure("invalid_args", err)
	if hasAutomaticMemory(mode) {
		if name == "instructions.read" {
			receipt.Error.Hint = instructionTopicHint(mode)
			return receipt
		}
		schema, _ := json.Marshal(input)
		hint := "Correct all arguments using this input schema: " + string(schema)
		if len(hint) > 512 {
			hint = "Read instructions.read with topic " + toolTopic(name) + " for the exact input schema, then correct all arguments together."
		}
		receipt.Error.Hint = hint
	}
	return receipt
}

// reasoningToolCall names a complete, known tool call that ends the reasoning; that call is never executed.
func reasoningToolCall(reasoning, mode string) string {
	text := strings.TrimSpace(reasoning)
	if unfenced := strings.TrimRight(text, "`"); len(text)-len(unfenced) >= 3 {
		text = strings.TrimSpace(unfenced)
	}
	if !strings.HasSuffix(text, "}") {
		return ""
	}
	for end, lines := len(text), 0; end > 0 && lines < 256; lines++ {
		start := strings.LastIndexByte(text[:end], '\n') + 1
		if line := strings.TrimLeft(text[start:end], " \t"); strings.HasPrefix(line, "{") {
			at := end - len(line)
			if at+mixedJSONSpan(text[at:]) == len(text) {
				return reasoningCallName(text[at:], mode)
			}
		} else if body, ok := stripToolCallJSONPrefix(line); ok {
			braceAt := end - len(body)
			if braceAt+mixedJSONSpan(text[braceAt:]) == len(text) {
				return reasoningCallName(text[end-len(line):], mode)
			}
		}
		end = start - 1
	}
	return ""
}

func reasoningCallName(candidate, mode string) string {
	if canonical, ok := inference.EnvelopeToolCall(candidate); ok {
		candidate = canonical
	}
	if request, err := parseToolReplyForMode(candidate, mode); err == nil && request != nil {
		return request.Name
	}
	return ""
}

// emptyReplyCallNotice asks the model once to send the call it left in its reasoning.
func emptyReplyCallNotice(tool string) inference.Message {
	return inference.Message{Role: "user", Content: "[Multidex] Your reply was empty. Your reasoning ended with a call to " + tool + ", but only the reply is read, so nothing was executed. If you still intend that call, send it as your reply now; otherwise answer the user."}
}

// lastReasoning is the end of the reasoning before this reply.
func lastReasoning(conv *conversation, run *activeTurn) string {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run {
		return ""
	}
	return run.thoughts
}

func appendToolObservation(messages []inference.Message, step ToolStep, notice string) []inference.Message {
	return append(messages, inference.Message{Role: "assistant", Content: step.Reply},
		inference.Message{Role: "user", Content: toolObservationWithProgress(step, notice)})
}

// Exhaustion is still bounded, but the user gets an explanation of the actual
// completed and remaining work instead of an empty turn. This last generation
// cannot dispatch tools, including tools emitted by the provider's own runner.
func (s *Service) finishToolResponse(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, system string, messages []inference.Message, code, detail string) (inference.Result, error) {
	notice := executionLimitNotice(detail)
	messages = append(messages, notice)
	if run.quotaLoop != nil {
		run.quotaLoop.FinalCode, run.quotaLoop.FinalDetail = code, detail
	}
	return s.finishToolResponseWithMessages(ctx, conv, run, turn, system, messages, code, detail)
}

func executionLimitNotice(detail string) inference.Message {
	return inference.Message{Role: "user", Content: "[Multidex execution limit] No further tool calls can execute in this turn. Answer the user in ordinary text using the receipts already collected. State what was completed and what remains unresolved; do not claim unfinished work succeeded. Reason: " + detail}
}

func (s *Service) finishToolResponseWithMessages(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, system string, messages []inference.Message, code, detail string) (inference.Result, error) {
	callContext := ctx
	var result inference.Result
	var err error
	for {
		result, err = s.generate(callContext, conv, run, turn, system, messages, true)
		var pressure *contextPressure
		if !errors.As(err, &pressure) {
			break
		}
		working, compactErr := s.attemptAutomaticContext(ctx, conv, run, turn)
		if compactErr != nil {
			return result, compactErr
		}
		canContinue := automaticContextSeriesContinues(conv, run, turn.Context, messages, working)
		assembly := working.Assembly
		turn.Context = &assembly
		messages = working.Messages
		if loop := run.quotaLoop; loop != nil {
			review := planReconciliation{pending: loop.PlanReviewPending, candidate: loop.PlanReviewCandidate}
			messages = review.withCandidate(messages)
		}
		messages = append(messages, executionLimitNotice(detail))
		callContext = ctx
		if !canContinue {
			callContext = context.WithValue(ctx, automaticContextAttemptKey{}, true)
		}
	}
	if err != nil {
		return result, err
	}
	request, parseErr := parseToolReplyForTurn(result.Text, turn.Mode, conv, run)
	if request != nil || parseErr != nil || (incompleteFinish(result.FinishReason) && possibleToolReply(result.Text)) {
		s.update(conv, run, func(current *Turn, _ *LiveState) { current.PendingReply = result.Text; current.Draft = "" })
		result.Text = ""
		return result, &Error{Code: code, Detail: detail}
	}
	continuedMessages, continued, steeringErr := s.applyQueuedSteeringAfter(ctx, conv, run, messages, &result)
	if steeringErr != nil {
		return result, steeringErr
	}
	if continued {
		// A new user input can still receive an answer inside this flow, but
		// does not reset exhausted error-recovery attempts.
		return s.finishToolResponse(ctx, conv, run, turn, system, continuedMessages, code, detail)
	}
	return result, nil
}

// outcomeUnknown: a changing action was sent, and nobody can say how it ended.
func outcomeUnknown(step ToolStep) bool {
	sent := step.State == "dispatch_intent" || step.State == "uncertain" || step.Receipt != nil && step.Receipt.MayHaveExecuted && !step.Receipt.OK
	return sent && toolStepMayMutate(step) && (step.Receipt == nil || !step.Receipt.TargetFailed)
}

// changedWork: results from before this step may no longer hold.
func changedWork(step ToolStep) bool {
	return step.Request != nil && step.Request.Name != "activity.set" && step.Request.Name != "plan.update" && step.Receipt != nil && step.Receipt.OK && toolStepMayMutate(step)
}

// finishedActions lists the changing actions among the first steps, unless
// later work gives a reason to run them again.
func finishedActions(steps []ToolStep, first int) map[string]bool {
	finished := map[string]bool{}
	for index, step := range steps {
		if !changedWork(step) {
			continue
		}
		if index >= first {
			return map[string]bool{}
		}
		finished[normalizedToolRequest(*step.Request)] = true
	}
	return finished
}

// Certainty and side effects are separate. A lost read can be retried; a lost
// write requires reconciliation. Only host-recorded contracts determine this.
func toolStepMayMutate(step ToolStep) bool {
	if step.Request == nil || step.Intent == nil {
		return true
	}
	switch step.Request.Name {
	case "instructions.read", "apps.list", "apps.describe", "apps.build_status", "results.read", "file.read", "schedules.list", "history.search", "history.read",
		"memory.history.search", "memory.history.read", "memory.lessons", "memory.status", "memory.tree", "memory.read", "memory.search", "memory.provenance", "memory.get", "memory.recall",
		"projects.status", "stacks.list", "stacks.probe", "stacks.resource", "stacks.status", "sources.versions", "sources.list", "sources.read", "sources.search", "ui.windows",
		"workers.list", "workers.get", "workers.wait", "workers.read", "context.status", "context.optimize":
		return false
	case "apps.call":
		var contract struct {
			Tool struct {
				SideEffects string `json:"side_effects"`
			} `json:"contract"`
		}
		return json.Unmarshal(step.Intent.Contract, &contract) != nil || contract.Tool.SideEffects != "read"
	case "ui.call":
		return !uiActionReads(step.Intent.Args)
	}
	return true
}

// Some OpenAI-compatible servers leave this exact closing sequence on a
// completed plain JSON call. No opening tags, prose or second object are
// accepted here. The ordinary parser, authorization and journal still run.
// The completion archive keeps the original unmodified provider response.
const providerToolTrailer = "</arg_value:opensource></tool_call:opensource></tool_calls:opensource>"

func trimProviderToolTrailer(text string) string {
	body, ok := strings.CutSuffix(strings.TrimSpace(text), providerToolTrailer)
	if !ok {
		return text
	}
	body = strings.TrimSpace(body)
	var header struct {
		Type string `json:"type"`
	}
	if !strings.HasPrefix(body, "{") || json.Unmarshal([]byte(body), &header) != nil || header.Type != "tool_call" {
		return text
	}
	return body
}

func formatRejection(step ToolStep) bool {
	if step.State != "rejected" || step.Request != nil || step.Intent != nil || step.Receipt == nil || step.Receipt.Error == nil || step.Receipt.MayHaveExecuted {
		return false
	}
	return step.Receipt.Error.Code == "invalid_tool_call" || step.Receipt.Error.Code == "incomplete_tool_reply"
}

// Keep the failed attempt for inspection, never as an example to imitate.
// Attach one receipt to the next dispatch only, including after compaction.
func withFormatRepair(conv *conversation, run *activeTurn, messages []inference.Message) []inference.Message {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run || len(conv.turns) == 0 {
		return messages
	}
	turn := conv.turns[len(conv.turns)-1]
	n := len(turn.Steps)
	if n == 0 || !formatRejection(turn.Steps[n-1]) {
		return messages
	}
	for _, input := range turn.Steering {
		if input.AfterStep == n {
			return messages
		}
	}
	step := turn.Steps[n-1]
	receipt := *step.Receipt
	problem := *receipt.Error
	if strings.Contains(problem.Message, "unexpected trailing text") || strings.Contains(problem.Message, ":opensource>") {
		problem.Message = "Extra text after a tool call. Nothing executed. Send exactly one JSON object and stop at its final closing brace."
	}
	receipt.Error = &problem
	step.Receipt = &receipt
	return append(messages[:len(messages):len(messages)], inference.Message{Role: "user", Content: toolObservationWithProgress(step, "Correct the format and continue. Do not repeat completed work.")})
}

// Detect cycles even across quota resumption. A successful step or fresh
// user instruction starts a new sequence. Bound varying malformed output
// as well, so a broken provider cannot generate forever.
func repeatedFormatFailure(conv *conversation, run *activeTurn) bool {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run || len(conv.turns) == 0 {
		return false
	}
	turn := conv.turns[len(conv.turns)-1]
	floor := 0
	for _, input := range turn.Steering {
		floor = max(floor, input.AfterStep)
	}
	n := len(turn.Steps)
	matches := 0
	for i := n - 1; i >= floor && formatRejection(turn.Steps[i]); i-- {
		if strings.TrimSpace(turn.Steps[i].Reply) == strings.TrimSpace(turn.Steps[n-1].Reply) {
			matches++
		}
		if matches >= 3 || n-i >= 12 {
			return true
		}
	}
	return false
}
