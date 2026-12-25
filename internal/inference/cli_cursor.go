// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/quardexus/agentkit"
)

// parseCursorNativeEvents consumes Cursor's documented stream-json transport
// without --stream-partial-output. Assistant events are complete messages;
// result.result concatenates their text, including intermediate commentary.
// Only the final message becomes the reply, after a valid terminal. The caller
// publishes it after process exit so a failed or canceled invocation never
// emits a success. Oversized lines carry a file Cursor read or wrote.
// https://cursor.com/docs/cli/reference/output-format
func parseCursorNativeEvents(r io.Reader, watch func([]byte) error) (string, error) {
	turn := cursorTurn{watch: watch}
	readErr := forEachStreamLine(r, cliStreamLineLimit, func(line []byte, oversized bool) bool {
		if len(line) != 0 && !oversized {
			turn.err = turn.observe(line)
		}
		return turn.err == nil
	})
	switch {
	case turn.err != nil:
		return "", turn.err
	case readErr != nil:
		return "", readErr
	case !turn.terminal:
		return "", fmt.Errorf("Cursor: %w", ErrIncompleteResponse)
	}
	return turn.reply, nil
}

type cursorTurn struct {
	watch              func([]byte) error
	lastMessage, reply string
	terminal           bool
	err                error
}

func (turn *cursorTurn) observe(line []byte) error {
	var event struct {
		Type      string  `json:"type"`
		Subtype   string  `json:"subtype"`
		SessionID string  `json:"session_id"`
		IsError   *bool   `json:"is_error"`
		Result    *string `json:"result"`
		Message   struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(line, &event); err != nil || event.Type == "" {
		return fmt.Errorf("Cursor: invalid stream-json event")
	}
	if turn.watch != nil {
		if err := turn.watch(line); err != nil {
			return err
		}
	}
	switch event.Type {
	case "assistant":
		if turn.terminal {
			return fmt.Errorf("Cursor: assistant message after terminal result")
		}
		if event.Message.Role != "assistant" {
			return fmt.Errorf("Cursor: invalid assistant message")
		}
		var text strings.Builder
		for _, part := range event.Message.Content {
			if part.Type == "text" {
				text.WriteString(part.Text)
			}
		}
		if text.Len() > 0 {
			turn.lastMessage = text.String()
		}
	case "result":
		if turn.terminal || event.Subtype != "success" || event.IsError == nil || *event.IsError || event.Result == nil || strings.TrimSpace(*event.Result) == "" {
			return fmt.Errorf("Cursor: missing or unsuccessful terminal result")
		}
		if event.SessionID == "" {
			return nativeSessionUnconfirmed{}
		}
		if agentkit.ValidateNativeID(agentkit.KindCursor, strings.ToLower(event.SessionID)) != nil {
			return fmt.Errorf("Cursor: invalid terminal session id")
		}
		turn.terminal, turn.reply = true, *event.Result
		if turn.lastMessage != "" {
			if !strings.HasSuffix(turn.reply, turn.lastMessage) {
				return fmt.Errorf("Cursor: terminal result disagrees with the final assistant message")
			}
			turn.reply = turn.lastMessage
		}
	}
	return nil
}
