// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"encoding/json"

	"github.com/quardexus/multidex/internal/inference"
)

const questionToolDefinitionJSON = `{"tool":"user.ask","description":"Ask one to three short clarifying questions when a missing user decision is necessary. Options are optional; allow_other permits a free-form answer (default true). The host displays the form and waits for its durable response without another model call. This is not a tool-permission or approval mechanism. Do not ask for information already provided.","input":{"type":"object","properties":{"questions":{"type":"array","minItems":1,"maxItems":3,"items":{"type":"object","properties":{"id":{"type":"string","minLength":1,"maxLength":128,"pattern":"^[A-Za-z0-9][A-Za-z0-9:_-]*$"},"header":{"type":"string","maxLength":160,"default":""},"question":{"type":"string","minLength":1,"maxLength":2048},"options":{"type":"array","maxItems":8,"items":{"type":"object","properties":{"label":{"type":"string","minLength":1,"maxLength":256},"description":{"type":"string","maxLength":1024}},"required":["label"],"additionalProperties":false}},"multiple":{"type":"boolean","default":false},"allow_other":{"type":"boolean","default":true},"secret":{"type":"boolean","default":false}},"required":["id","question"],"additionalProperties":false}}},"required":["questions"],"additionalProperties":false}}`

func nativeQuestionSystemRules(kind string) string {
	name := ""
	switch kind {
	case "codex":
		name = "request_user_input"
	case "claude":
		name = "AskUserQuestion"
	default:
		return ""
	}
	return "\nNative clarification exception: " + name + " is connected to this conversation's user-question form and may be used for a missing user decision. This explicitly overrides any earlier prohibition of runner tools only for that question tool. Its answer resumes the same turn; do not repeat the question as a separate host call. Never call it for progress/status, examples, interface tests, placeholders or dummy questions/options. It is optional: if no user decision is missing, continue working or finish normally without calling it. A rejected question is not a user answer or consent; correct a genuinely necessary question or continue without asking. Clarifications do not grant tool permission or approve effects. Other task actions still use the listed Multidex tools.\n"
}

func questionPromptsFromArgs(raw json.RawMessage) ([]inference.QuestionPrompt, error) {
	var args struct {
		Questions []struct {
			inference.QuestionPrompt
			AllowOther *bool `json:"allow_other"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	prompts := make([]inference.QuestionPrompt, len(args.Questions))
	for i, input := range args.Questions {
		prompts[i] = input.QuestionPrompt
		prompts[i].AllowOther = input.AllowOther == nil || *input.AllowOther
	}
	return prompts, validateQuestionPrompts(prompts)
}

func (s *Service) callQuestionTool(ctx context.Context, conv *conversation, scope CallScope, raw json.RawMessage) (json.RawMessage, error) {
	prompts, err := questionPromptsFromArgs(raw)
	if err != nil {
		return nil, err
	}
	conv.mu.Lock()
	run := conv.active
	conv.mu.Unlock()
	if run == nil || run.id != scope.TurnID {
		return nil, context.Canceled
	}
	question, err := s.askQuestion(ctx, conv, run, QuestionRecord{
		QuestionID: "question-" + hashString(scope.TurnID + "\n" + scope.StepID)[:32],
		StepID:     scope.StepID, Source: "own", Blocking: true, Questions: prompts,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		QuestionID string                              `json:"question_id"`
		Answers    map[string]inference.QuestionAnswer `json:"answers"`
	}{question.QuestionID, question.Answers})
}

func (s *Service) askNativeQuestion(ctx context.Context, conv *conversation, run *activeTurn, input inference.NativeQuestionRequest) (inference.NativeQuestionResponse, error) {
	for _, value := range []string{input.ThreadID, input.TurnID, input.ItemID} {
		if !boundedQuestionText(value, 512, true) {
			return inference.NativeQuestionResponse{}, &Error{Code: "invalid", Detail: "invalid native question identity"}
		}
	}
	question, err := s.askQuestion(ctx, conv, run, QuestionRecord{
		QuestionID: "question-" + hashString(run.id + "\nnative\n" + input.ThreadID + "\n" + input.TurnID + "\n" + input.ItemID)[:32],
		Source:     "native", Questions: input.Questions, Blocking: input.Blocking,
		NativeThreadID: input.ThreadID, NativeTurnID: input.TurnID, NativeItemID: input.ItemID,
	})
	if err != nil {
		return inference.NativeQuestionResponse{}, err
	}
	return inference.NativeQuestionResponse{Answers: question.Answers}, nil
}
