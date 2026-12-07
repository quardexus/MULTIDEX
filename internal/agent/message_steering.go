// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
)

// SteeringInput is a real user message admitted between complete tool steps.
// Its position remains explicit in history and survives context optimization.
type SteeringInput struct {
	Instructions  *string      `json:"instructions,omitempty"`
	RequestID     string       `json:"request_id"`
	Text          string       `json:"text"`
	TextTruncated bool         `json:"text_truncated,omitempty"`
	Attachments   []Attachment `json:"attachments,omitempty"`
	AfterStep     int          `json:"after_step"`
	AcceptedAt    time.Time    `json:"accepted_at"`
	// Keeps each follow-up's request identity exact across effort changes or
	// a pending fallback switch. Missing on older same-route follow-ups.
	Route            *FallbackRoute    `json:"route,omitempty"`
	EffortAdjustment *EffortAdjustment `json:"effort_adjustment,omitempty"`
	// A forced input can continue after a normal streaming answer finished.
	// Its prior answer remains visible/in context; reasoning stays in the call archive.
	PreviousOutput          string `json:"previous_output,omitempty"`
	PreviousOutputTruncated bool   `json:"previous_output_truncated,omitempty"`
	PreviousCompletionID    string `json:"previous_completion_id,omitempty"`
}

func cloneSteering(inputs []SteeringInput, preview bool) []SteeringInput {
	out := append([]SteeringInput(nil), inputs...)
	for i := range out {
		out[i].Instructions = cloneTaskInstructionInput(out[i].Instructions)
		out[i].Attachments = append([]Attachment(nil), out[i].Attachments...)
		out[i].Route = cloneFallback(out[i].Route)
		out[i].EffortAdjustment = cloneEffortAdjustment(out[i].EffortAdjustment)
		if preview {
			out[i].Text, out[i].TextTruncated = clipUTF8(out[i].Text, 2048)
			out[i].PreviousOutput, out[i].PreviousOutputTruncated = clipUTF8(out[i].PreviousOutput, 2048)
		}
	}
	return out
}

func turnAttachments(turn Turn) []Attachment {
	out := append([]Attachment(nil), turn.Attachments...)
	for _, input := range turn.Steering {
		out = append(out, input.Attachments...)
	}
	return out
}

func acceptedTurnRequest(turn Turn, requestID string) (SendRequest, bool) {
	request := SendRequest{RequestID: requestID, Text: turn.Text, Provider: turn.Provider, Model: turn.Model, Effort: turn.Effort, AgentMode: turn.AgentMode}
	request.Instructions = cloneTaskInstructionInput(turn.Instructions)
	if turn.RequestID == requestID {
		request.Fallback = cloneFallback(turn.Fallback)
		request.questionReply = cloneQuestionReply(turn.QuestionReply)
	}
	files := turn.Attachments
	if turn.RequestID != requestID {
		found := false
		for _, input := range turn.Steering {
			if input.RequestID == requestID {
				request.Text, files = input.Text, input.Attachments
				request.Instructions = cloneTaskInstructionInput(input.Instructions)
				if input.Route != nil {
					request.Provider, request.Model, request.Effort = input.Route.Provider, input.Route.Model, input.Route.Effort
					request.AgentMode = ""
				}
				found = true
				break
			}
		}
		if !found {
			return SendRequest{}, false
		}
	}
	for _, file := range files {
		request.Attachments = append(request.Attachments, file.ID)
	}
	return request, true
}

func appendSteeringAt(messages []inference.Message, turn Turn, afterStep int) []inference.Message {
	return append(messages, turnInputs(turn, runInputMark{}, &afterStep, false)...)
}

func validateSteering(turn Turn) error {
	if err := validateExecutionEffort(turn); err != nil {
		return err
	}
	if len(turn.Steering) > maxQueuedMessages {
		return fmt.Errorf("too many turn follow-up messages")
	}
	seen := map[string]bool{turn.RequestID: true}
	previous := 0
	for _, input := range turn.Steering {
		if !ValidTaskInstructions(input.Instructions) || !legacyIDPattern.MatchString(input.RequestID) || seen[input.RequestID] || input.AfterStep < previous || input.AfterStep > len(turn.Steps) || input.AcceptedAt.IsZero() || input.TextTruncated ||
			!utf8.ValidString(input.Text) || len(input.Text) > maxInputBytes || strings.TrimSpace(input.Text) == "" && len(input.Attachments) == 0 || validateTurnAttachments(input.Attachments) != nil ||
			!utf8.ValidString(input.PreviousOutput) || len(input.PreviousOutput) > maxOutputBytes || input.PreviousOutputTruncated || input.PreviousCompletionID != "" && !archiveCallName.MatchString(input.PreviousCompletionID) || ValidateFallbackRoute(input.Route) != nil || validateEffortAdjustment(input.EffortAdjustment, input.Route) != nil {
			return fmt.Errorf("invalid admitted follow-up message")
		}
		seen[input.RequestID] = true
		previous = input.AfterStep
	}
	return nil
}

// applyQueuedSteering is the own-LLM safe point. No model/tool is running in
// this goroutine here. The turn is committed first; a failed queue receipt
// write can therefore recover from that durable turn without double delivery.
func (s *Service) applyQueuedSteering(ctx context.Context, conv *conversation, run *activeTurn, messages []inference.Message) ([]inference.Message, error) {
	messages, _, err := s.applyQueuedSteeringAfter(ctx, conv, run, messages, nil)
	return messages, err
}

func (s *Service) applyQueuedSteeringAfter(ctx context.Context, conv *conversation, run *activeTurn, messages []inference.Message, previous *inference.Result) ([]inference.Message, bool, error) {
	return s.applyQueuedSteeringBoundary(ctx, conv, run, messages, previous, true)
}

// A candidate final may still require a bounded host review. Drain real user
// steering first, retaining PreviousOutput as usual, without closing admission
// until the caller knows that this is the actual final boundary.
func (s *Service) applyQueuedSteeringBoundary(ctx context.Context, conv *conversation, run *activeTurn, messages []inference.Message, previous *inference.Result, closeFinal bool) ([]inference.Message, bool, error) {
	var event Event
	continued := false
	err := func() error {
		s.admissions.RLock()
		defer s.admissions.RUnlock()
		if s.isClosed() || ctx.Err() != nil {
			return context.Canceled
		}
		conv.queueWrites.Lock()
		defer conv.queueWrites.Unlock()
		conv.writes.Lock()
		defer conv.writes.Unlock()
		conv.mu.Lock()
		if conv.active != run || conv.live.Stopping {
			conv.mu.Unlock()
			return context.Canceled
		}
		turn := conv.turns[len(conv.turns)-1]
		if !ownAgentTurn(turn) {
			conv.mu.Unlock()
			return nil
		}
		q := cloneMessageQueue(conv.queue)
		turn.Steering = cloneSteering(turn.Steering, false)
		indices := []int{}
		queueChanged := false
		for i, item := range q.Items {
			if item.State != "steering" || item.TurnID != run.id {
				continue
			}
			if len(turn.Steering) >= maxQueuedMessages {
				break
			}
			if !taskInstructionsMatch(turn, item.Request.Instructions) {
				q.Items[i].State, q.Items[i].TurnID = "queued", ""
				queueChanged = true
				continue
			}
			route := executionRoute(turn)
			sameRoute := item.Request.Provider == route.Provider && item.Request.Model == route.Model && item.SteeringFallback == (turn.FallbackSwitch != nil)
			if item.SteeringEffort && !sameRoute {
				// Never silently drop an explicitly changed effort when fallback
				// won the race. Its complete original request remains queued.
				q.Items[i].State, q.Items[i].TurnID = "queued", ""
				queueChanged = true
				continue
			}
			turn.Steering = append(turn.Steering, SteeringInput{Instructions: cloneTaskInstructionInput(item.Request.Instructions), RequestID: item.Request.RequestID, Text: item.Request.Text, Attachments: append([]Attachment(nil), item.Files...), AfterStep: len(turn.Steps), AcceptedAt: time.Now().UTC()})
			turn.Steering[len(turn.Steering)-1].Route = &FallbackRoute{Provider: item.Request.Provider, Model: item.Request.Model, Effort: item.Request.Effort}
			if sameRoute && item.Request.Effort != route.Effort {
				// A correction admitted just before a fallback keeps its original
				// identity/text, but cannot overwrite the fallback's effort.
				effort := item.Request.Effort
				turn.ExecutionEffort = &effort
			}
			indices = append(indices, i)
		}
		if len(indices) == 0 {
			if previous != nil && closeFinal {
				// The final-answer boundary and steering admission share the queue
				// gate: a later Force sees unavailable instead of false acceptance.
				run.steeringClosed = true
			}
			if queueChanged {
				event = Event{SessionID: conv.meta.ID, TurnID: run.id, Revision: conv.revision}
				conv.mu.Unlock()
				return s.saveMessageQueue(conv, q)
			}
			conv.mu.Unlock()
			return nil
		}
		if previous != nil {
			first := len(turn.Steering) - len(indices)
			turn.Steering[first].PreviousOutput = previous.Text
			turn.Steering[first].PreviousCompletionID = turn.CompletionID
			turn.PendingReply, turn.Draft = "", ""
		}
		turn.Revision = conv.revision + 1
		conv.mu.Unlock()
		if err := s.store.save(conv.meta.ID, turn); err != nil {
			return &Error{Code: "storage", Detail: err.Error()}
		}
		conv.mu.Lock()
		conv.turns[len(conv.turns)-1] = turn
		conv.revision, conv.durable = turn.Revision, turn.Revision
		if previous != nil {
			conv.live = LiveState{Stopping: conv.live.Stopping}
		}
		event = Event{SessionID: conv.meta.ID, TurnID: run.id, Revision: turn.Revision}
		conv.mu.Unlock()
		if previous != nil && previous.Text != "" {
			messages = append(messages, inference.Message{Role: "assistant", Content: previous.Text})
		}
		for _, i := range indices {
			item := q.Items[i]
			messages = append(messages, turnUserMessage(Turn{Text: item.Request.Text, Attachments: item.Files}))
			finishQueuedMessage(&q.Items[i], "accepted", run.id)
		}
		continued = true
		return s.saveMessageQueue(conv, q)
	}()
	if event.SessionID != "" {
		s.publish(event)
	}
	return messages, continued, err
}
