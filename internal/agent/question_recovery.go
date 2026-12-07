// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"reflect"
)

// user.ask only waits on the host's durable question record. A restart can
// interrupt that wait before its derived tool receipt is saved; it cannot
// cause an unknown external effect. Recover only the exact local intent and
// question, including an answer that reached disk before the tool receipt.
func recoverQuestionStep(turn Turn, step ToolStep) (ToolStep, bool) {
	if turn.State != "running" && turn.State != "interrupted" || step.Request == nil || step.Request.Name != "user.ask" ||
		step.Intent == nil || step.Intent.Capability != "user.ask" || step.Intent.CallID != "local:"+turn.ID+":"+step.ID {
		return step, false
	}
	switch step.State {
	case "dispatch_intent":
		if step.Receipt != nil {
			return step, false
		}
	case "uncertain":
		// Compatibility with hosts that treated a waiting question like an
		// external tool when recovering after process termination.
		if step.Receipt == nil || step.Receipt.OK || step.Receipt.Error == nil || step.Receipt.Error.Code != "process_restart" {
			return step, false
		}
	case "failed":
		if step.Receipt == nil || step.Receipt.OK || step.Receipt.MayHaveExecuted || step.Receipt.Error == nil ||
			step.Receipt.Error.Code != "tool_error" && step.Receipt.Error.Code != "cancelled" || step.Receipt.Error.Message != context.Canceled.Error() {
			return step, false
		}
	default:
		return step, false
	}
	requested, err := questionPromptsFromArgs(step.Request.Args)
	if err != nil {
		return step, false
	}
	intended, err := questionPromptsFromArgs(step.Intent.Args)
	if err != nil || !reflect.DeepEqual(requested, intended) || validateTurnQuestions(turn) != nil {
		return step, false
	}
	questionID := "question-" + hashString(turn.ID + "\n" + step.ID)[:32]
	for _, question := range turn.Questions {
		if question.QuestionID != questionID || question.StepID != step.ID || question.TurnID != turn.ID ||
			question.Source != "own" || !question.Blocking || !reflect.DeepEqual(question.Questions, intended) {
			continue
		}
		receipt := &ToolReceipt{CallID: step.Intent.CallID}
		switch question.State {
		case "answered":
			receipt.OK = true
			receipt.Result, _ = json.Marshal(struct {
				QuestionID string `json:"question_id"`
				Answers    any    `json:"answers"`
			}{question.QuestionID, question.Answers})
			step.State, step.ResultRef = "completed", turn.ID+"/"+step.ID
		case "waiting", "interrupted":
			if question.State == "waiting" && turn.State != "running" {
				return step, false
			}
			step.State = "rejected"
			receipt.Error = &ToolError{Code: "question_interrupted", Message: "The question was interrupted without a user answer; no external action was performed."}
		default:
			return step, false
		}
		step.Receipt = receipt
		return step, true
	}
	return step, false
}
