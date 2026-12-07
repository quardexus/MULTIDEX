// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

type codexQuestionBridge struct {
	ctx              context.Context
	cancel           context.CancelFunc
	ready            chan struct{}
	threadID, turnID string
	handler          func(context.Context, NativeQuestionRequest) (NativeQuestionResponse, error)
	descendants      *codexDescendants
}

func newCodexQuestionBridge(ctx context.Context, handler func(context.Context, NativeQuestionRequest) (NativeQuestionResponse, error)) *codexQuestionBridge {
	ctx, cancel := context.WithCancel(ctx)
	return &codexQuestionBridge{ctx: ctx, cancel: cancel, ready: make(chan struct{}), handler: handler}
}

func (bridge *codexQuestionBridge) activate(threadID, turnID string) {
	bridge.threadID, bridge.turnID = threadID, turnID
	close(bridge.ready)
}

func (bridge *codexQuestionBridge) request(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	select {
	case <-bridge.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-bridge.ctx.Done():
		return nil, bridge.ctx.Err()
	}
	callCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(bridge.ctx, cancel)
	defer func() { stop(); cancel() }()
	var wire struct {
		ThreadID  string `json:"threadId"`
		TurnID    string `json:"turnId"`
		ItemID    string `json:"itemId"`
		Blocking  *bool  `json:"isBlocking"`
		Questions []struct {
			ID       string           `json:"id"`
			Header   string           `json:"header"`
			Question string           `json:"question"`
			Options  []QuestionOption `json:"options"`
			Other    bool             `json:"isOther"`
			Secret   bool             `json:"isSecret"`
		} `json:"questions"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.ItemID == "" || len(wire.ItemID) > 256 {
		return nil, fmt.Errorf("native question does not belong to this active turn")
	}
	var childTurn context.Context
	if wire.ThreadID == bridge.threadID {
		if wire.TurnID != bridge.turnID {
			return nil, fmt.Errorf("native question does not belong to this active turn")
		}
	} else {
		if bridge.descendants == nil {
			return nil, fmt.Errorf("native question does not belong to this active turn")
		}
		var err error
		childTurn, err = bridge.descendants.questionTurn(callCtx, wire.ThreadID, wire.TurnID)
		if err != nil {
			return nil, err
		}
	}
	request := NativeQuestionRequest{ThreadID: wire.ThreadID, TurnID: wire.TurnID, ItemID: wire.ItemID, Blocking: true}
	if wire.Blocking != nil {
		request.Blocking = *wire.Blocking
	}
	for _, q := range wire.Questions {
		request.Questions = append(request.Questions, QuestionPrompt{ID: q.ID, Header: q.Header, Question: q.Question, Options: q.Options, AllowOther: q.Other || len(q.Options) == 0, Secret: q.Secret})
	}
	if err := validateNativeQuestions(request.Questions); err != nil {
		return nil, err
	}
	if childTurn != nil {
		stopChild := context.AfterFunc(childTurn, cancel)
		defer stopChild()
		if childTurn.Err() != nil {
			return nil, fmt.Errorf("native child question turn already ended")
		}
	}
	if err := callCtx.Err(); err != nil {
		return nil, err
	}
	if err := bridge.ctx.Err(); err != nil {
		return nil, err
	}
	response, err := bridge.handler(callCtx, request)
	if err != nil {
		return nil, err
	}
	if err := callCtx.Err(); err != nil {
		return nil, err
	}
	if err := bridge.ctx.Err(); err != nil {
		return nil, err
	}
	if childTurn != nil && childTurn.Err() != nil {
		return nil, fmt.Errorf("native child question turn ended before its answer was accepted")
	}
	if err := validateNativeQuestionAnswers(request.Questions, response); err != nil {
		return nil, err
	}
	return json.Marshal(response)
}

func validateNativeQuestions(questions []QuestionPrompt) error {
	if len(questions) == 0 || len(questions) > 4 {
		return fmt.Errorf("native question count is unsupported")
	}
	seen := map[string]bool{}
	for _, q := range questions {
		if !validQuestionText(q.ID, 128) || seen[q.ID] || !validQuestionText(q.Question, 8192) || len(q.Header) > 128 || !utf8.ValidString(q.Header) || len(q.Options) > 16 {
			return fmt.Errorf("invalid native question")
		}
		seen[q.ID] = true
		labels := map[string]bool{}
		for _, option := range q.Options {
			if !validQuestionText(option.Label, 1024) || labels[option.Label] || len(option.Description) > 8192 || !utf8.ValidString(option.Description) {
				return fmt.Errorf("invalid native question option")
			}
			labels[option.Label] = true
		}
	}
	return nil
}

func validQuestionText(value string, limit int) bool {
	return len(value) <= limit && strings.TrimSpace(value) != "" && utf8.ValidString(value)
}

func validateNativeQuestionAnswers(questions []QuestionPrompt, response NativeQuestionResponse) error {
	if len(response.Answers) != len(questions) {
		return fmt.Errorf("native question answer set is incomplete")
	}
	for _, q := range questions {
		answer, ok := response.Answers[q.ID]
		if !ok || len(answer.Answers) == 0 || len(answer.Answers) > 16 || !q.Multiple && len(answer.Answers) != 1 {
			return fmt.Errorf("invalid native question answer count")
		}
		seen := map[string]bool{}
		for _, value := range answer.Answers {
			if !validQuestionText(value, 16384) || seen[value] {
				return fmt.Errorf("invalid native question answer")
			}
			seen[value] = true
			if !q.AllowOther && len(q.Options) > 0 {
				found := false
				for _, option := range q.Options {
					found = found || option.Label == value
				}
				if !found {
					return fmt.Errorf("native question answer is not an allowed option")
				}
			}
		}
	}
	return nil
}
