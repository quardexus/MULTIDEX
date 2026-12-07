// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

// ContextOccupancy is the context the agent's last model call carried: a
// native session's whole input (cached share included) or an own agent's
// prompt. WindowTokens is the model's window when the provider reported it.
type ContextOccupancy struct {
	Tokens       int64     `json:"tokens"`
	WindowTokens *int64    `json:"window_tokens,omitempty"`
	Source       string    `json:"source,omitempty"`
	TurnID       string    `json:"turn_id,omitempty"`
	ObservedAt   time.Time `json:"observed_at,omitempty"`
}

// contextOccupancy reads the last reported context size of the conversation's
// latest turn: the final call, else its latest tool step that reported one.
func contextOccupancy(turns []Turn) *ContextOccupancy {
	if len(turns) == 0 {
		return nil
	}
	turn := turns[len(turns)-1]
	own := ownAgentTurn(turn)
	candidates := []*inference.CompletionUsage{turn.Usage}
	at := []time.Time{turn.AcceptedAt}
	if turn.FinishedAt != nil {
		at[0] = *turn.FinishedAt
	}
	for index := len(turn.Steps) - 1; index >= 0; index-- {
		step := turn.Steps[index]
		candidates = append(candidates, step.Usage)
		observed := step.StartedAt
		if step.FinishedAt != nil {
			observed = *step.FinishedAt
		}
		at = append(at, observed)
	}
	for index, usage := range candidates {
		if usage == nil {
			continue
		}
		tokens := usage.ContextTokens
		if tokens == nil && own {
			// An own agent sends its whole prompt on every call.
			tokens = usage.InputTokens
		}
		if tokens == nil || *tokens <= 0 {
			continue
		}
		return &ContextOccupancy{Tokens: *tokens, WindowTokens: usage.ContextWindowTokens, Source: usage.Source, TurnID: turn.ID, ObservedAt: at[index]}
	}
	return nil
}
