// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/agent/subagents"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/inference"
)

func toolFailure(code string, err error) ToolReceipt {
	message, _ := clipUTF8(err.Error(), 1024)
	return ToolReceipt{Error: &ToolError{Code: code, Message: message}}
}

func normalizedToolRequest(request ToolRequest) string {
	var args interface{}
	decoder := json.NewDecoder(bytes.NewReader(request.Args))
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil {
		return request.Name + "\n" + string(request.Args)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return request.Name + "\n" + string(request.Args)
	}
	return request.Name + "\n" + string(raw)
}

// callTool is the single entry of every tool call of a conversation, subagents
// included, so the tool policy of the agent is checked here.
func (s *Service) callTool(ctx context.Context, conv *conversation, scope CallScope, request ToolRequest, commit func(ToolIntent) error) ToolReceipt {
	// A remembered memory name or topic gets no data once the user turned it off.
	if (isMemoryTool(request.Name) || request.Name == "instructions.read" && memoryTopicRequested(request.Args)) && !s.memoryEnabledWithoutInitialization() {
		return toolFailure("disabled", memoryDisabledError())
	}
	if isWorkerTool(request.Name) || request.Name == "context.optimize" {
		conv.mu.Lock()
		external := len(conv.turns) > 0 && !ownAgentTurn(conv.turns[len(conv.turns)-1])
		conv.mu.Unlock()
		if external {
			return toolFailure("external_agent", fmt.Errorf("external agents manage their own context and delegation; this operation belongs to the Multidex LLM agent"))
		}
	}
	permit, refusal := s.permitTool(ctx, conv, scope, request)
	if refusal != nil {
		return *refusal
	}
	scope.OwnerApproved = permit != nil && permit.approved
	receipt := s.dispatchTool(ctx, conv, scope, request, permit.guard(commit))
	if permit != nil && permit.changed {
		return *refusedCall(codeToolChanged, fmt.Sprintf("%q changed while the call was being decided. Nothing was executed.", permit.target.name()),
			"Read its current contract, then repeat the call if it is still needed.")
	}
	return receipt
}

// engineTool reports a tool that the engine runs itself; the tool host has the rest.
func engineTool(name string) bool {
	switch name {
	case "user.ask", "activity.set", "plan.update", "file.read", "instructions.read", "results.read", "history.search", "history.read":
		return true
	}
	return isWorkerTool(name) || isContextTool(name) || isMemoryTool(name)
}

// engineToolArguments validates the arguments of an engine tool and fills in defaults.
func engineToolArguments(mode string, request ToolRequest) (contract json.RawMessage, object map[string]interface{}, raw json.RawMessage, invalid *ToolReceipt) {
	contract, supported := ToolContractForMode(request.Name, mode)
	if !supported {
		receipt := toolFailure("unsupported_mode", fmt.Errorf("tool %q is unavailable in %s", request.Name, mode))
		return nil, nil, nil, &receipt
	}
	var definition struct {
		Input map[string]interface{} `json:"input"`
	}
	_ = json.Unmarshal(contract, &definition)
	var args interface{}
	decoder := json.NewDecoder(bytes.NewReader(request.Args))
	decoder.UseNumber()
	err := decoder.Decode(&args)
	if err == nil {
		args, err = appcontract.ApplyDefaultsAndValidate(definition.Input, args)
	}
	if err != nil {
		receipt := toolInputFailure(mode, request.Name, definition.Input, err)
		return nil, nil, nil, &receipt
	}
	object = args.(map[string]interface{})
	raw, _ = json.Marshal(object)
	return contract, object, raw, nil
}

func (s *Service) dispatchTool(ctx context.Context, conv *conversation, scope CallScope, request ToolRequest, commit func(ToolIntent) error) (receipt ToolReceipt) {
	defer func() {
		if recovered := recover(); recovered != nil {
			receipt = toolFailure("tool_panic", fmt.Errorf("tool adapter panic: %v", recovered))
			receipt.MayHaveExecuted = true
		}
	}()
	if !engineTool(request.Name) {
		return s.deps.Tools.Call(ctx, scope, request, commit)
	}
	contract, object, raw, invalid := engineToolArguments(scope.Mode, request)
	if invalid != nil {
		return *invalid
	}
	if request.Name == "activity.set" {
		if err := s.validateActivitySelection(conv, raw); err != nil {
			return toolFailure("invalid_args", err)
		}
	}
	if request.Name == "plan.update" {
		if _, err := validatePlan(raw); err != nil {
			return toolFailure("invalid_args", err)
		}
	}
	if request.Name == "user.ask" {
		if _, err := questionPromptsFromArgs(raw); err != nil {
			return toolFailure("invalid_args", err)
		}
	}
	var preparedWorker *WorkerRequest
	if request.Name == "workers.start" {
		prepared, prepareErr := s.prepareWorkerTool(scope, raw)
		if prepareErr != nil {
			return toolFailure("invalid_args", prepareErr)
		}
		preparedWorker = &prepared
	}
	var preparedContext *PreparedOptimization
	if request.Name == "context.optimize" {
		prepared, prepareErr := s.prepareContextTool(scope, raw)
		if prepareErr != nil {
			return toolFailure("invalid_args", prepareErr)
		}
		preparedContext = &prepared
	}
	callID := "local:" + scope.TurnID + ":" + scope.StepID
	if err := commit(ToolIntent{CallID: callID, Capability: request.Name, Args: raw, Contract: contract}); err != nil {
		return toolFailure("journal_failed", err)
	}
	if err := ctx.Err(); err != nil {
		return toolFailure("cancelled", err)
	}
	var result json.RawMessage
	var err error
	if request.Name == "user.ask" {
		result, err = s.callQuestionTool(ctx, conv, scope, raw)
	} else if request.Name == "activity.set" || request.Name == "plan.update" {
		result = raw
	} else if request.Name == "file.read" {
		var window struct {
			ID     string `json:"id"`
			Offset int    `json:"offset"`
			Limit  int    `json:"limit"`
		}
		if err = json.Unmarshal(raw, &window); err == nil {
			var found FileWindow
			found, err = s.readAttachedFile(scope, window.ID, window.Offset, window.Limit)
			if err == nil {
				result, err = boundedFileWindow(found)
			}
		}
	} else if request.Name == "instructions.read" {
		result, err = readInstruction(object["topic"].(string), scope.Mode)
		if err == nil && hasAutomaticMemory(scope.Mode) {
			result = s.instructionReadResult(conv, scope, result)
		}
	} else if request.Name == "history.search" || request.Name == "history.read" {
		result, err = s.callHistoryTool(scope, request.Name, raw)
	} else if isWorkerTool(request.Name) {
		result, err = s.callWorkerTool(ctx, scope, request.Name, raw, preparedWorker)
	} else if isContextTool(request.Name) {
		result, err = s.callContextTool(ctx, scope, request.Name, preparedContext)
	} else if isMemoryTool(request.Name) {
		result, err = s.callMemoryTool(ctx, scope, request.Name, raw)
	} else {
		// Decode normalized defaults without rounding integral offsets.
		var window struct {
			Ref    string `json:"ref"`
			Offset int    `json:"offset"`
			Limit  int    `json:"limit"`
		}
		if err = json.Unmarshal(raw, &window); err == nil {
			var hidden bool
			if hidden, err = s.workingResultRemoved(conv, window.Ref); err == nil && hidden {
				err = &Error{Code: "not_found", Detail: "this result was changed or removed in the working history"}
			}
			var found TextWindow
			if err == nil {
				found, err = readResult(conv, window.Ref, window.Offset, window.Limit)
			}
			if err == nil {
				result, err = json.Marshal(found)
			}
		}
	}
	if err != nil {
		receipt = toolFailure("tool_error", err)
		var classified *Error
		if errors.As(err, &classified) {
			receipt.Error.Code = classified.Code
		}
		if request.Name == "results.read" && hasAutomaticMemory(scope.Mode) && receipt.Error.Hint == "" {
			receipt.Error.Hint = "Pass the original truncated step's result_ref (not a previous results.read step's ref), an offset below its total result_chars, and limit between 1 and 4096 (follow next_read when provided)."
		}
		receipt.CallID = callID
		return receipt
	}
	return ToolReceipt{OK: true, Result: result, CallID: callID}
}

func (s *Service) runTools(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, system string, messages []inference.Message) (finalResult inference.Result, finalErr error) {
	actions, corrections := 0, 0
	recoverTools := hasAutomaticMemory(turn.Mode)
	uncertain := map[string]bool{}
	refused := map[string]bool{} // by the tool policy, since the last successful call
	previousSchemaInvalid := ""
	var discovery discoveryProgress
	var reads readProgress
	readRetries := 0
	nextProfile := turn.RequestedProfile
	automaticAttempted := false
	automaticBlocked := false
	var planReview planReconciliation
	var savedLoop *quotaToolLoop
	retiredBudgetRetry, retiredBudgetNotice := false, false
	emptyReplyRetried := false
	const retiredBudgetContinuation = "[Multidex continuation] The former tool-action count limit has been removed. Continue the unfinished request using the saved results and plan. Do not repeat completed actions."
	resumingFallback := run.fallbackResumeLoop != nil
	if resumingFallback {
		savedLoop, run.fallbackResumeLoop = run.fallbackResumeLoop, nil
	} else if cp := run.quotaResume; cp != nil {
		savedLoop, nextProfile = cp.Loop, cp.Profile
	}
	progress := func() *quotaToolLoop {
		loop := &quotaToolLoop{Actions: actions, Corrections: corrections, ReadRetries: readRetries, PreviousSchemaInvalid: previousSchemaInvalid,
			Uncertain: uncertain, Refused: refused, DiscoverySeen: discovery.seen, DiscoveryFailed: discovery.failed, ReadKey: reads.key, ReadResult: reads.result, ReadRef: reads.ref, ReadRepeats: reads.repeats,
			AutomaticAttempted: automaticAttempted, AutomaticBlocked: automaticBlocked}
		planReview.save(loop)
		return loop
	}
	// Capture the counters after the last receipt, including terminal tool
	// errors. A different provider retains progress and the recovery state.
	defer func() {
		finalCode, finalDetail := "", ""
		if run.quotaLoop != nil {
			finalCode, finalDetail = run.quotaLoop.FinalCode, run.quotaLoop.FinalDetail
		}
		conv.mu.Lock()
		stepCount := len(conv.turns[len(conv.turns)-1].Steps)
		conv.mu.Unlock()
		run.quotaLoop = progress()
		run.quotaLoop.Actions = max(actions, stepCount)
		run.quotaLoop.FinalCode, run.quotaLoop.FinalDetail = finalCode, finalDetail
		if run.pause.said != "" && finalErr == nil {
			finalResult.Text = run.pause.reply(finalResult.Text)
		} else if run.pause.said != "" {
			s.update(conv, run, func(current *Turn, _ *LiveState) { current.Draft = run.pause.reply(current.Draft) })
		}
		if strings.TrimSpace(finalResult.Text) == "" && planReview.candidate != "" {
			// Preserve earlier findings as a draft when review/finalization
			// produces no text. Do not replace Result: empty/incomplete/error
			// outcomes must retain their original failure classification.
			s.update(conv, run, func(current *Turn, _ *LiveState) {
				if current.Draft == "" {
					current.Draft = planReview.candidate
				}
			})
		}
	}()
	completed := map[string]bool{}
	if turn.FallbackSwitch != nil {
		conv.mu.Lock()
		completed = finishedActions(conv.turns[len(conv.turns)-1].Steps, turn.FallbackSwitch.AfterStep)
		conv.mu.Unlock()
	}
	if state := savedLoop; state != nil {
		planReview.restore(state, conv, run)
		actions, corrections, readRetries = state.Actions, state.Corrections, state.ReadRetries
		previousSchemaInvalid, uncertain = state.PreviousSchemaInvalid, state.Uncertain
		if uncertain == nil {
			uncertain = map[string]bool{}
		}
		if refused = state.Refused; refused == nil {
			refused = map[string]bool{}
		}
		discovery = discoveryProgress{seen: state.DiscoverySeen, failed: state.DiscoveryFailed}
		reads = readProgress{key: state.ReadKey, result: state.ReadResult, ref: state.ReadRef, repeats: state.ReadRepeats}
		automaticAttempted, automaticBlocked = state.AutomaticAttempted, state.AutomaticBlocked
		if state.FinalCode == "tool_budget" {
			// The turn was saved while it had to explain a limit of tool actions,
			// which is gone. Resume the work without replaying completed tools.
			if run.quotaNative != nil {
				// The native retry proof pins the entire logical input and pending
				// delta. First settle that exact call; send the new policy only in
				// a subsequent ordinary delta, after its successful response.
				retiredBudgetRetry = true
			} else {
				corrections = max(0, corrections-1)
				resumed := make([]inference.Message, 0, len(messages)+1)
				obsolete := executionLimitNotice(state.FinalDetail).Content
				for _, message := range messages {
					if message.Role != "user" || message.Content != obsolete {
						resumed = append(resumed, message)
					}
				}
				messages = append(resumed, inference.Message{Role: "user", Content: retiredBudgetContinuation})
			}
		} else if state.FinalCode != "" {
			turn.RequestedProfile = nextProfile
			if resumingFallback {
				messages = planReview.withCandidate(messages)
				messages = append(messages, executionLimitNotice(state.FinalDetail))
			}
			return s.finishToolResponseWithMessages(ctx, conv, run, turn, system, messages, state.FinalCode, state.FinalDetail)
		}
	}
	if resumingFallback {
		messages = planReview.withPendingNotice(messages)
		run.pause.asked = false // the new provider has not seen the question
	}
	exhausted := func(code, detail string) (inference.Result, error) {
		run.quotaLoop.Actions, run.quotaLoop.Corrections = actions, corrections
		run.quotaLoop.ReadRetries = readRetries
		if automaticBlocked {
			ctx = context.WithValue(ctx, automaticContextAttemptKey{}, true)
		}
		return s.finishToolResponse(ctx, conv, run, turn, system, messages, code, detail)
	}
	for {
		if err := ctx.Err(); err != nil {
			return inference.Result{}, err
		}
		if retiredBudgetNotice {
			messages = append(messages, inference.Message{Role: "user", Content: retiredBudgetContinuation})
			retiredBudgetNotice = false
		}
		var steeringErr error
		if run.quotaResume == nil {
			previousLength := len(messages)
			messages, steeringErr = s.applyQueuedSteering(ctx, conv, run, messages)
			if len(messages) != previousLength {
				planReview.userInput()
			}
		}
		if steeringErr != nil {
			return inference.Result{}, steeringErr
		}
		if run.quotaResume == nil {
			s.update(conv, run, func(current *Turn, live *LiveState) {
				current.Draft = run.pause.said
				current.PendingReply = ""
				run.thoughts = ""
				*live = LiveState{Stopping: live.Stopping}
			})
		}
		started := time.Now().UTC()
		attempt := turn
		attempt.RequestedProfile = nextProfile
		nextProfile = turn.RequestedProfile
		callContext := ctx
		if automaticAttempted || automaticBlocked {
			callContext = context.WithValue(ctx, automaticContextAttemptKey{}, true)
		}
		inputMark := currentRunInputMark(conv, run)
		run.quotaLoop = progress()
		if retiredBudgetRetry {
			// A second quota pause must retain the pending migration across a
			// restart. The obsolete finalization disappears only after success.
			run.quotaLoop.FinalCode, run.quotaLoop.FinalDetail = savedLoop.FinalCode, savedLoop.FinalDetail
		}
		dispatch := messages
		if recoverTools && corrections > 0 && !run.pause.asked && run.quotaResume == nil {
			dispatch = withFormatRepair(conv, run, messages)
		}
		result, err := s.generate(callContext, conv, run, attempt, system, dispatch, true)
		inputs := newRunInputs(conv, run, inputMark)
		if len(inputs) > 0 {
			planReview.userInput()
			planReview.save(run.quotaLoop)
		}
		messages = append(messages, inputs...)
		var pressure *contextPressure
		if errors.As(err, &pressure) {
			automaticAttempted = true
			working, compactErr := s.attemptAutomaticContext(ctx, conv, run, turn)
			if compactErr != nil {
				return result, compactErr
			}
			canContinue := automaticContextSeriesContinues(conv, run, turn.Context, messages, working)
			messages = planReview.withPendingNotice(working.Messages)
			run.pause.asked = false
			assembly := working.Assembly
			// The compressible prior-turn prefix cannot grow within this turn.
			// An invalid/non-reducing summary must not be retried after every tool.
			if contextCheckpointID(turn.Context) == contextCheckpointID(&assembly) {
				automaticBlocked = true
			}
			// A bounded packet can make genuine progress without yet leaving the
			// required reserve. Reinspect the rebuilt request before another
			// optimizer job; never send the parent merely to refresh capacity.
			automaticAttempted = !canContinue
			turn.Context = &assembly
			continue
		}
		automaticAttempted = false
		if !result.NativeCall && recoverTools && err == nil && result.FinishReason == "stop" {
			result.Text = trimProviderToolTrailer(result.Text)
		}
		spoken, control := "", result.Text
		if result.NativeCall {
			spoken, control = splitNativeCall(result.Text)
		}
		request, parseErr := parseToolReplyForTurn(control, turn.Mode, conv, run)
		truncatedCall := recoverTools && err == nil && (result.FinishReason == "length" || result.FinishReason == "max_tokens") && (request != nil || parseErr != nil || possibleToolReply(result.Text))
		if truncatedCall {
			request = nil
			parseErr = fmt.Errorf("tool reply was cut off before completion; nothing was executed. Return a complete smaller call, splitting file changes across builds if needed")
		}
		if err != nil || (incompleteFinish(result.FinishReason) && !truncatedCall) {
			if request != nil || parseErr != nil || possibleToolReply(result.Text) {
				s.update(conv, run, func(current *Turn, _ *LiveState) { current.PendingReply = result.Text; current.Draft = "" })
				result.Text = ""
				if err == nil {
					err = &Error{Code: "incomplete_tool_reply", Detail: "provider stopped before an accepted tool decision"}
				}
			}
			return result, err
		}
		if retiredBudgetRetry {
			retiredBudgetRetry, retiredBudgetNotice = false, true
			corrections = max(0, corrections-1)
			run.quotaLoop.FinalCode, run.quotaLoop.FinalDetail = "", ""
			if request == nil && parseErr == nil {
				// The old pinned retry may still answer its obsolete stop notice.
				// Echo exactly what the CLI holds, then continue with a fresh host
				// delta instead of treating that intermediate response as final.
				messages = append(messages, inference.Message{Role: "assistant", Content: result.Text})
				continue
			}
		}
		if request == nil && parseErr == nil {
			reply := result.Text
			result.Text = run.pause.reply(reply)
			continuedMessages, continued, steeringErr := s.applyQueuedSteeringBoundary(ctx, conv, run, messages, &result, false)
			if steeringErr != nil {
				return result, steeringErr
			}
			if continued {
				run.pause.settle(conv)
				planReview.userInput()
				messages = continuedMessages
				continue
			}
			// One retry when the call was left in the reasoning; that call itself never runs.
			if recoverTools && !emptyReplyRetried && strings.TrimSpace(reply) == "" && ctx.Err() == nil && subagents.ProviderMode(executionTurn(attempt).Provider) == subagents.Own {
				if tool := reasoningToolCall(lastReasoning(conv, run), turn.Mode); tool != "" {
					emptyReplyRetried = true
					messages = append(messages, emptyReplyCallNotice(tool))
					continue
				}
			}
			if !planReview.attempted && strings.TrimSpace(result.Text) != "" && len(result.Text) <= maxOutputBytes && ctx.Err() == nil {
				if afterStep, needed := needsTaskPlanReview(conv, run, turn.Mode); needed {
					planReview.attempted, planReview.pending, planReview.afterStep = true, true, afterStep
					planReview.candidate = result.Text
					planReview.rememberCompleted(conv, run)
					// Preserve the candidate for review. The native cursor skips
					// its exact assistant echo and sends only the new host note.
					messages = planReview.withPendingNotice(messages)
					continue
				}
			}
			if !planReview.pending && ctx.Err() == nil && run.pause.due(conv, run, turn.Mode, result.Text) {
				messages = run.pause.ask(conv, run, messages, result.Text)
				continue
			}
			// Recheck under the queue gate: a Force may have arrived while
			// inspecting the plan. Only now is steering admission closed.
			continuedMessages, continued, steeringErr = s.applyQueuedSteeringAfter(ctx, conv, run, messages, &result)
			if steeringErr != nil {
				return result, steeringErr
			}
			run.pause.settle(conv)
			if continued {
				planReview.userInput()
				messages = continuedMessages
				continue
			}
			return result, nil
		}
		emptyReplyRetried = false
		conv.mu.Lock()
		number := len(conv.turns[len(conv.turns)-1].Steps) + 1
		completionID := conv.turns[len(conv.turns)-1].CompletionID
		conv.mu.Unlock()
		step := ToolStep{CompletionID: completionID, ID: fmt.Sprintf("step-%d", number), Reply: result.Text, Request: request, StartedAt: started,
			FinishReason: result.FinishReason, ReportedModel: result.ReportedModel, Usage: result.Usage, Capacity: result.Capacity.Clone(), DurationMS: result.DurationMS}
		if hasAutomaticMemory(turn.Mode) {
			if request == nil && parseErr != nil {
				// Keep a bounded display preview; the complete prose is recoverable
				// from Reply without doubling a potentially large journal record.
				step.Commentary, step.CommentaryTruncated = clipUTF8(mixedToolCommentary(result.Text), viewFieldBytes)
			} else if request != nil && parseErr == nil {
				if commentary := cmp.Or(spoken, trailingCallCommentary(control, turn.Mode)); commentary != "" {
					step.Commentary, step.CommentaryTruncated = clipUTF8(commentary, viewFieldBytes)
				}
			}
		}
		run.pause.asked = false
		if run.pause.said != "" && request != nil {
			step.Commentary, step.CommentaryTruncated = clipUTF8(joinReplies(run.pause.said, step.Commentary), viewFieldBytes)
			run.pause.settle(conv)
		}
		result.Text = "" // Control text is diagnostic, never a normal final answer.
		requestKey := ""
		completedReplay := request != nil && completed[normalizedToolRequest(*request)]
		reviewReplay := planReview.pending && request != nil && planReview.completed[normalizedToolRequest(*request)]
		if completedReplay {
			parseErr = fmt.Errorf("this action already completed before fallback; use its saved receipt and continue with the remaining work")
		} else if reviewReplay {
			parseErr = fmt.Errorf("this action already completed before plan reconciliation; use its saved receipt and continue with the remaining work")
		}
		if recoverTools {
			code, rejected := "invalid_tool_call", parseErr
			if completedReplay {
				code = "fallback_completed_action"
			} else if reviewReplay {
				code = "plan_review_completed_action"
			}
			if request != nil {
				requestKey = normalizedToolRequest(*request)
			}
			switch {
			case truncatedCall:
				code = "incomplete_tool_reply"
			case rejected != nil:
			case uncertain[requestKey]:
				code, rejected = "uncertain_replay", fmt.Errorf("this same action has an uncertain outcome and was not repeated; inspect the current state instead")
			case discovery.repeated(*request):
				code, rejected = "discovery_no_progress", fmt.Errorf("this discovery request already failed with these arguments; read the relevant catalogue or correct the request")
			case requestKey == previousSchemaInvalid:
				code, rejected = "invalid_tool_args", fmt.Errorf("these arguments were already rejected; correct them using the reported schema error")
			case refused[refusalKey(*request, codeDeniedByOwner)]:
				code, rejected = codeDeniedByOwner, fmt.Errorf("the owner has just denied exactly this call; it was not put to them again")
			case reads.repeated(*request, turn.Mode):
				code, rejected = "tool_no_progress", fmt.Errorf("the same read already returned identical evidence twice; use saved result_ref %q and choose a different next step. This repeat was not executed", reads.ref)
			}
			if rejected != nil {
				if err := s.rejectToolStep(ctx, conv, run, &step, toolReplyFailure(code, rejected)); err != nil {
					return result, err
				}
				if !formatRejection(step) {
					messages = appendToolObservation(messages, step, "The rejected call was not executed. Correct it or choose another way to complete the user's request.")
				}
				actions++
				if code == "tool_no_progress" {
					if readRetries >= 2 {
						return result, &Error{Code: code, Detail: "Repeated tool loop did not recover after two higher-temperature attempts; no repeated tool was executed"}
					}
					readRetries++
					nextProfile = inference.ProfileAgentLoopRecovery
					if readRetries == 2 {
						nextProfile = inference.ProfileAgentLoopRecoveryHot
					}
					continue
				}
				corrections++
				if formatRejection(step) {
					// Different attempts can still make progress. Stop a repeating
					// loop without spending the rest of the task on identical replies.
					if corrections >= 3 && repeatedFormatFailure(conv, run) {
						return exhausted(code, "Repeated invalid tool format. These attempts executed nothing.")
					}
				} else if corrections >= 3 {
					return exhausted(code, rejected.Error())
				}
				continue
			}
		} else {
			if hasContextTools(turn.Mode) && request != nil && parseErr == nil && discovery.repeated(*request) {
				failed := toolFailure("discovery_no_progress", fmt.Errorf("repeated identical failed discovery request without new relevant catalogue or capability data; the tool was not called"))
				if err := s.rejectToolStep(ctx, conv, run, &step, failed); err != nil {
					return result, err
				}
				return result, &Error{Code: "discovery_no_progress", Detail: failed.Error.Message}
			}
			if hasHistoryTools(turn.Mode) && request != nil && parseErr == nil {
				requestKey = normalizedToolRequest(*request)
				if previousSchemaInvalid != "" && requestKey == previousSchemaInvalid {
					failed := toolFailure("invalid_tool_args", fmt.Errorf("repeated identical tool request after invalid_args; the tool was not called"))
					if err := s.rejectToolStep(ctx, conv, run, &step, failed); err != nil {
						return result, err
					}
					return result, &Error{Code: "invalid_tool_args", Detail: failed.Error.Message}
				}
				previousSchemaInvalid = ""
			} else if hasHistoryTools(turn.Mode) {
				previousSchemaInvalid = ""
			}
			if parseErr != nil {
				code := "invalid_tool_call"
				if completedReplay {
					code = "fallback_completed_action"
				}
				failed := toolReplyFailure(code, parseErr)
				if err := s.rejectToolStep(ctx, conv, run, &step, failed); err != nil {
					return result, err
				}
				corrections++
				if corrections > 1 {
					return result, &Error{Code: code, Detail: failed.Error.Message}
				}
				messages = append(messages, inference.Message{Role: "assistant", Content: step.Reply}, inference.Message{Role: "user", Content: toolObservation(step) + "\nReturn a corrected whole-message tool object, or answer in ordinary text."})
				continue
			}
		}
		actions++
		response, committed, commitErr, err := s.executeToolStep(ctx, conv, run, turn, &step)
		if err != nil {
			return result, err
		}
		if shouldPauseForProjectPlan(step) {
			// The host immediately hands control to the interactive stack
			// recommendation card without spending an extra LLM round-trip.
			return result, nil
		}
		if request.Name == "plan.update" {
			planReview.observePlanReceipt(conv, run, step.ID)
		}
		if hasContextTools(turn.Mode) {
			discovery.observe(*request, response)
		}
		if hasHistoryTools(turn.Mode) && step.Intent == nil && !response.OK && !response.MayHaveExecuted && response.Error != nil && response.Error.Code == "invalid_args" {
			previousSchemaInvalid = requestKey
		} else {
			previousSchemaInvalid = ""
		}
		if commitErr != nil {
			return result, &Error{Code: "tool_journal", Detail: commitErr.Error()}
		}
		if step.State == "uncertain" && (!recoverTools || !committed) {
			return result, &Error{Code: "tool_uncertain", Detail: response.Error.Message}
		}
		if changedWork(step) {
			clear(completed)
			planReview.completed = nil
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		repeatedRefusal := false
		if response.OK {
			clear(refused)
		} else if key := refusalKey(*request, response.Error.Code); key != "" && step.Intent == nil {
			repeatedRefusal, refused[key] = refused[key], true
		}
		progressNotice := ""
		if recoverTools {
			// A later mistake gets its own correction opportunity after actual
			// progress; one typo must not poison the rest of a long task.
			if response.OK {
				corrections = 0
			}
			if repeatedRefusal {
				corrections++
			}
			if outcomeUnknown(step) {
				uncertain[requestKey] = true
				progressNotice = "The last action may have executed. Inspect its current state or saved receipt before deciding what remains; do not assume failure or repeat an uncertain mutation."
			} else if response.TargetFailed && toolStepMayMutate(step) {
				progressNotice = "The application answered that this action failed. Read its message before trying again: a part of the action may have taken effect."
			}
		}
		if hasAutomaticMemory(turn.Mode) {
			if readNotice := reads.observe(step); readNotice != "" {
				progressNotice = readNotice
			} else if response.OK {
				readRetries = 0
			}
		}
		if recoverTools && checklistMilestone(step) {
			if plan := taskPlanForRun(conv, run, turn.Mode); plan == nil || !plan.Active {
				progressNotice = strings.TrimSpace(progressNotice + " Start the visible checklist with plan.update now. projects.plan selects the build stack only.")
			}
		}
		if hint := s.lessonCandidateNotice(conv, step); hint != "" {
			if progressNotice != "" {
				progressNotice += " "
			}
			progressNotice += hint
		}
		activated, _ := contextOptimizationResult(response.Result)
		if request.Name == "context.optimize" && response.OK && activated {
			working, rebuildErr := s.refreshContextAfterOptimization(conv, run)
			if rebuildErr != nil {
				return result, rebuildErr
			}
			messages = planReview.withPendingNotice(working.Messages)
			assembly := working.Assembly
			turn.Context = &assembly
		} else {
			messages = append(messages, inference.Message{Role: "assistant", Content: step.Reply}, inference.Message{Role: "user", Content: toolObservationWithProgress(step, progressNotice)})
		}
		if repeatedRefusal && !recoverTools {
			return result, &Error{Code: response.Error.Code, Detail: response.Error.Message}
		}
		if repeatedRefusal && corrections >= 3 {
			return exhausted(response.Error.Code, response.Error.Message)
		}
	}
}

// rejectToolStep records a call that was not executed.
func (s *Service) rejectToolStep(ctx context.Context, conv *conversation, run *activeTurn, step *ToolStep, receipt ToolReceipt) error {
	now := time.Now().UTC()
	step.Receipt, step.State, step.FinishedAt = &receipt, "rejected", &now
	return s.persistToolStep(ctx, conv, run, *step, false)
}

// executeToolStep runs the call of a step. Its intent is saved before anything
// can happen (committed), its receipt afterwards.
func (s *Service) executeToolStep(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, step *ToolStep) (response ToolReceipt, committed bool, commitErr, err error) {
	scope := CallScope{SessionID: conv.meta.ID, TurnID: turn.ID, StepID: step.ID, Mode: turn.Mode}
	called := false
	response = s.callTool(ctx, conv, scope, *step.Request, func(intent ToolIntent) error {
		if called {
			commitErr = fmt.Errorf("tool intent callback called more than once")
			return commitErr
		}
		called = true
		step.Intent = &intent
		step.State = "dispatch_intent"
		commitErr = s.persistToolStep(ctx, conv, run, *step, true)
		committed = commitErr == nil
		return commitErr
	})
	if response.OK && !committed {
		response = toolFailure("unrecorded_execution", fmt.Errorf("tool returned success without a durable intent"))
		response.MayHaveExecuted = true
	}
	if response.OK && len(response.Result) > 0 && (!json.Valid(response.Result) || len(response.Result) > 128<<10) {
		response = toolFailure("invalid_tool_result", fmt.Errorf("tool result is invalid JSON or exceeds 128 KiB"))
		response.MayHaveExecuted = committed
	}
	if !response.OK && response.Error == nil {
		response = toolFailure("invalid_tool_receipt", fmt.Errorf("tool returned neither success nor an error"))
		response.MayHaveExecuted = committed
	}
	if len(response.Result) > 0 && json.Valid(response.Result) {
		response.Result, _ = json.Marshal(response.Result)
	}
	step.Receipt = &response
	step.State = "completed"
	if len(response.Result) > 0 {
		step.ResultRef = turn.ID + "/" + step.ID
	}
	if !response.OK {
		step.State = "failed"
		if response.MayHaveExecuted && !response.TargetFailed {
			step.State = "uncertain"
		}
	}
	now := time.Now().UTC()
	step.FinishedAt = &now
	err = s.persistToolStep(ctx, conv, run, *step, false)
	return response, committed, commitErr, err
}

func incompleteFinish(reason string) bool {
	switch reason {
	case "length", "max_tokens", "max_turn_requests", "content_filter", "refusal", "model_context_window_exceeded":
		return true
	}
	return false
}
