// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/quardexus/agentkit"
)

// parseCursorNativeEvents consumes Cursor's documented stream-json transport
// without --stream-partial-output. Assistant events are complete messages;
// result.result concatenates their text, including intermediate commentary.
// Preserve the previous --output-format text behavior: only the final message
// becomes the reply, after a valid terminal. The caller publishes it after
// process exit so a failed or canceled invocation never emits a success.
// https://cursor.com/docs/cli/reference/output-format
func parseCursorNativeEvents(r io.Reader, watch func([]byte) error) (string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	var lastMessage, reply string
	terminal := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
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
			return "", fmt.Errorf("Cursor: invalid stream-json event")
		}
		if watch != nil {
			if err := watch(line); err != nil {
				return "", err
			}
		}
		switch event.Type {
		case "assistant":
			if terminal {
				return "", fmt.Errorf("Cursor: assistant message after terminal result")
			}
			if event.Message.Role != "assistant" {
				return "", fmt.Errorf("Cursor: invalid assistant message")
			}
			var text strings.Builder
			for _, part := range event.Message.Content {
				if part.Type == "text" {
					text.WriteString(part.Text)
				}
			}
			if text.Len() > 0 {
				lastMessage = text.String()
			}
		case "result":
			if terminal || event.Subtype != "success" || event.IsError == nil || *event.IsError || event.Result == nil || strings.TrimSpace(*event.Result) == "" {
				return "", fmt.Errorf("Cursor: missing or unsuccessful terminal result")
			}
			if event.SessionID == "" {
				return "", nativeSessionUnconfirmed{}
			}
			if agentkit.ValidateNativeID(agentkit.KindCursor, strings.ToLower(event.SessionID)) != nil {
				return "", fmt.Errorf("Cursor: invalid terminal session id")
			}
			terminal, reply = true, *event.Result
			if lastMessage != "" {
				if !strings.HasSuffix(reply, lastMessage) {
					return "", fmt.Errorf("Cursor: terminal result disagrees with the final assistant message")
				}
				reply = lastMessage
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if !terminal {
		return "", fmt.Errorf("Cursor: %w", ErrIncompleteResponse)
	}
	return reply, nil
}
