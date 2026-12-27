// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/quardexus/agentkit"
)

// Claude's native AskUserQuestion uses the SDK control protocol. It is the
// only request this bridge allows. Other permission requests still get a
// denial, even though dontAsk must become manual for a question to reach the
// SDK host. Exact Read grants and other native-tool restrictions remain.
func claudeQuestionArgs(args []string) []string {
	args = append([]string(nil), args...)
	prompts := false
	for index := 0; index+1 < len(args); index++ {
		switch args[index] {
		case "--permission-mode":
			args[index+1] = "manual"
		case "--permission-prompts":
			args[index+1], prompts = "host", true
		}
	}
	if !prompts {
		args = append(args, "--permission-prompts", "host")
	}
	// Managed calls already carry these. A direct native caller must not let
	// user-configured MCP tools auto-approve around the host deny handler.
	for _, flag := range []string{"--safe-mode", "--strict-mcp-config"} {
		if !slices.Contains(args, flag) {
			args = append(args, flag)
		}
	}
	return append(args, "--input-format", "stream-json", "--permission-prompt-tool", "stdio")
}

type claudeQuestionBridge struct {
	ctx              context.Context
	cancel           context.CancelFunc
	threadID, turnID string
	prompt           string
	handler          func(context.Context, NativeQuestionRequest) (NativeQuestionResponse, error)
	steering         *claudeNativeSteering
	reader           *io.PipeReader
	writer           *io.PipeWriter
	outbound         chan []byte
	stopProcess      context.CancelFunc
	mu               sync.Mutex
	failure          error
	pending          map[string]context.CancelFunc
	// These fields are only touched by the stdout parser.
	initialized bool
	seen        map[string]bool
}

func newClaudeQuestionBridge(ctx context.Context, threadID, prompt string, handler func(context.Context, NativeQuestionRequest) (NativeQuestionResponse, error)) *claudeQuestionBridge {
	ctx, cancel := context.WithCancel(ctx)
	// Claude identifies a question by tool_use_id, without a separate turn ID.
	// Use the UUID we put on this exact input frame as the turn correlation.
	turnID, _ := agentkit.NewNativeSessionID(agentkit.KindClaude)
	return &claudeQuestionBridge{ctx: ctx, cancel: cancel, threadID: threadID, turnID: turnID, prompt: prompt, handler: handler,
		outbound: make(chan []byte, 16), pending: map[string]context.CancelFunc{}, seen: map[string]bool{}}
}

const claudeInitializeRequest = "multidex-initialize"

func (bridge *claudeQuestionBridge) initializeFrame() map[string]any {
	return map[string]any{"type": "control_request", "request_id": claudeInitializeRequest, "request": map[string]any{"subtype": "initialize"}}
}

func (bridge *claudeQuestionBridge) userFrame() map[string]any {
	return map[string]any{"type": "user", "session_id": bridge.threadID, "uuid": bridge.turnID, "parent_tool_use_id": nil,
		"message": map[string]any{"role": "user", "content": bridge.prompt}}
}

// The archive records the exact initial frames, without later private answers.
func (bridge *claudeQuestionBridge) initialInput() string {
	initialize, _ := json.Marshal(bridge.initializeFrame())
	user, _ := json.Marshal(bridge.userFrame())
	return string(initialize) + "\n" + string(user) + "\n"
}

func (bridge *claudeQuestionBridge) input(stopProcess context.CancelFunc) io.Reader {
	bridge.reader, bridge.writer = io.Pipe()
	bridge.stopProcess = stopProcess
	return bridge.reader
}

func (bridge *claudeQuestionBridge) start() {
	go func() {
		<-bridge.ctx.Done()
		_ = bridge.writer.Close()
	}()
	go func() {
		for {
			select {
			case <-bridge.ctx.Done():
				return
			case frame := <-bridge.outbound:
				if _, err := bridge.writer.Write(append(frame, '\n')); err != nil {
					if bridge.ctx.Err() == nil {
						bridge.fail(fmt.Errorf("Claude control input write failed"))
					}
					return
				}
			}
		}
	}()
	bridge.send(bridge.initializeFrame())
}

func (bridge *claudeQuestionBridge) send(frame any) {
	raw, err := json.Marshal(frame)
	if err != nil {
		bridge.fail(fmt.Errorf("Claude control response is invalid or too large"))
		return
	}
	select {
	case <-bridge.ctx.Done():
	case bridge.outbound <- raw:
	default:
		bridge.fail(fmt.Errorf("Claude control response queue overflow"))
	}
}

func (bridge *claudeQuestionBridge) close() {
	bridge.cancel()
	if bridge.writer != nil {
		_ = bridge.writer.Close()
	}
}

func (bridge *claudeQuestionBridge) fail(err error) error {
	bridge.mu.Lock()
	if bridge.failure == nil {
		bridge.failure = err
	}
	err = bridge.failure
	bridge.mu.Unlock()
	bridge.close()
	if bridge.stopProcess != nil {
		bridge.stopProcess()
	}
	return err
}

func (bridge *claudeQuestionBridge) err() error {
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	return bridge.failure
}

func (bridge *claudeQuestionBridge) reply(id string, response any) {
	bridge.send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": response}})
}

func (bridge *claudeQuestionBridge) observe(line []byte) error {
	var event struct {
		Type            string `json:"type"`
		RequestID       string `json:"request_id"`
		SessionID       string `json:"session_id"`
		ParentToolUseID string `json:"parent_tool_use_id"`
		IsError         *bool  `json:"is_error"`
		Response        struct {
			RequestID string `json:"request_id"`
			Subtype   string `json:"subtype"`
		} `json:"response"`
		Request struct {
			Subtype   string          `json:"subtype"`
			ToolName  string          `json:"tool_name"`
			ToolUseID string          `json:"tool_use_id"`
			AgentID   string          `json:"agent_id"`
			Input     json.RawMessage `json:"input"`
		} `json:"request"`
	}
	if json.Unmarshal(line, &event) != nil {
		return nil
	}
	if event.SessionID != "" && event.SessionID != bridge.threadID {
		return bridge.fail(fmt.Errorf("Claude control event belongs to a different native session"))
	}
	if bridge.steering != nil {
		if err := bridge.steering.observe(line); err != nil {
			return err
		}
	}
	switch event.Type {
	case "control_response":
		if event.Response.RequestID == claudeInitializeRequest && !bridge.initialized {
			if event.Response.Subtype != "success" {
				return bridge.fail(fmt.Errorf("Claude control initialization failed"))
			}
			bridge.initialized = true
			bridge.send(bridge.userFrame())
		}
	case "control_cancel_request":
		bridge.mu.Lock()
		cancel := bridge.pending[event.RequestID]
		bridge.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	case "control_request":
		if !bridge.initialized || !validQuestionText(event.RequestID, 256) || len(line) > 1<<20 || bridge.seen[event.RequestID] || len(bridge.seen) >= 128 {
			return bridge.fail(fmt.Errorf("invalid or duplicate Claude control request"))
		}
		bridge.seen[event.RequestID] = true
		if event.Request.Subtype != "can_use_tool" {
			bridge.send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": event.RequestID, "error": "Multidex does not support this native control request"}})
			return nil
		}
		deny := map[string]any{"behavior": "deny", "message": "Multidex only handles native clarification questions; this tool action is not authorized"}
		if bridge.handler == nil || event.Request.ToolName != "AskUserQuestion" || event.Request.AgentID != "" || event.ParentToolUseID != "" || !validQuestionText(event.Request.ToolUseID, 256) {
			bridge.reply(event.RequestID, deny)
			return nil
		}
		request, questions, err := bridge.parse(event.Request.ToolUseID, event.Request.Input)
		if err != nil {
			bridge.reply(event.RequestID, map[string]any{"behavior": "deny", "message": "Invalid native clarification questions: " + err.Error()})
			return nil
		}
		ctx, cancel := context.WithCancel(bridge.ctx)
		bridge.mu.Lock()
		if len(bridge.pending) >= 8 {
			bridge.mu.Unlock()
			cancel()
			return bridge.fail(fmt.Errorf("too many pending Claude questions"))
		}
		bridge.pending[event.RequestID] = cancel
		bridge.mu.Unlock()
		go func() {
			defer cancel()
			response, err := bridge.handler(ctx, request)
			bridge.mu.Lock()
			delete(bridge.pending, event.RequestID)
			bridge.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			if err != nil || validateNativeQuestionAnswers(request.Questions, response) != nil {
				bridge.reply(event.RequestID, map[string]any{"behavior": "deny", "message": "The clarification was not answered"})
				return
			}
			answers := map[string]any{}
			for _, q := range request.Questions {
				values := response.Answers[q.ID].Answers
				if q.Multiple {
					answers[q.Question] = values
				} else {
					answers[q.Question] = values[0]
				}
			}
			bridge.reply(event.RequestID, map[string]any{"behavior": "allow", "updatedInput": map[string]any{"questions": questions, "answers": answers}})
		}()
	case "result":
		if event.IsError != nil && bridge.steering == nil {
			bridge.close()
		}
	}
	return bridge.err()
}

func (bridge *claudeQuestionBridge) parse(itemID string, input json.RawMessage) (NativeQuestionRequest, json.RawMessage, error) {
	var wire struct {
		Questions json.RawMessage `json:"questions"`
	}
	var questions []struct {
		Question string           `json:"question"`
		Header   string           `json:"header"`
		Options  []QuestionOption `json:"options"`
		Multiple bool             `json:"multiSelect"`
	}
	if json.Unmarshal(input, &wire) != nil || json.Unmarshal(wire.Questions, &questions) != nil {
		return NativeQuestionRequest{}, nil, fmt.Errorf("invalid Claude questions")
	}
	request := NativeQuestionRequest{ThreadID: bridge.threadID, TurnID: bridge.turnID, ItemID: itemID, Blocking: true}
	seen := map[string]bool{}
	for index, q := range questions {
		if len(q.Options) < 2 || len(q.Options) > 4 || seen[q.Question] || strings.TrimSpace(q.Question) == "" {
			return NativeQuestionRequest{}, nil, fmt.Errorf("invalid Claude question options or duplicate text")
		}
		seen[q.Question] = true
		request.Questions = append(request.Questions, QuestionPrompt{ID: fmt.Sprintf("q%d", index+1), Header: q.Header, Question: q.Question, Options: q.Options, Multiple: q.Multiple, AllowOther: true})
	}
	if err := validateNativeQuestions(request.Questions); err != nil {
		return NativeQuestionRequest{}, nil, err
	}
	if err := ValidateQuestionContent(request.Questions); err != nil {
		return NativeQuestionRequest{}, nil, err
	}
	return request, wire.Questions, nil
}
