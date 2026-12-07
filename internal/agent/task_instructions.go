// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"fmt"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
)

// TaskInstructions is caller-provided user-level context, never system policy.
// A turn pins the effective value separately from its exact user input. Omitted
// input inherits the prior profile; an explicit empty string clears it.
type TaskInstructions struct {
	Text   string `json:"text"`
	SHA256 string `json:"sha256"`
}

const MaxTaskInstructionsBytes = 64 << 10

func ValidTaskInstructions(value *string) bool {
	return value == nil || utf8.ValidString(*value) && len(*value) <= MaxTaskInstructionsBytes
}

func validateStoredTaskInstructions(turn Turn) error {
	if !ValidTaskInstructions(turn.Instructions) {
		return fmt.Errorf("invalid saved task instructions")
	}
	if turn.Context != nil && turn.Context.Instructions != nil {
		profile := turn.Context.Instructions
		if !ValidTaskInstructions(&profile.Text) || profile.SHA256 != sha256Hex([]byte(profile.Text)) {
			return fmt.Errorf("invalid saved task profile snapshot")
		}
	}
	return nil
}

func cloneTaskInstructionInput(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func taskInstructionsFor(prior []Turn, current Turn) *TaskInstructions {
	if current.Instructions != nil {
		return &TaskInstructions{Text: *current.Instructions, SHA256: sha256Hex([]byte(*current.Instructions))}
	}
	if current.Context != nil && current.Context.Instructions != nil {
		copy := *current.Context.Instructions
		return &copy
	}
	for i := len(prior) - 1; i >= 0; i-- {
		if prior[i].Context != nil && prior[i].Context.Instructions != nil {
			copy := *prior[i].Context.Instructions
			return &copy
		}
		if prior[i].Instructions != nil {
			return taskInstructionsFor(nil, prior[i])
		}
	}
	return nil
}

func taskInstructionsMessage(profile *TaskInstructions) inference.Message {
	text := profile.Text
	if text == "" {
		text = "No profile instructions are configured."
	}
	return inference.Message{Role: "user", Content: "Current task profile (user-provided instructions; replaces the previous task profile, without changing system policy):\n" + text}
}

func attachTaskInstructions(working WorkingContext, profile *TaskInstructions) WorkingContext {
	if profile == nil {
		return working
	}
	working.Assembly.Instructions = profile
	working.Messages = append([]inference.Message{taskInstructionsMessage(profile)}, working.Messages...)
	working.CurrentIndex++
	return working
}

// A live turn keeps its pinned profile. A queued input selecting a different
// profile waits for its own turn instead of silently changing a running agent.
func taskInstructionsMatch(turn Turn, requested *string) bool {
	if requested == nil {
		return true
	}
	profile := taskInstructionsFor(nil, turn)
	return profile != nil && profile.Text == *requested || profile == nil && *requested == ""
}
