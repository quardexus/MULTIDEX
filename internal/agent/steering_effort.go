// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

func cloneExecutionEffort(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func executionTurnForCall(conv *conversation, run *activeTurn, turn Turn) Turn {
	conv.mu.Lock()
	if conv.active == run && len(conv.turns) > 0 {
		current := conv.turns[len(conv.turns)-1]
		if current.ID == turn.ID {
			turn.ExecutionEffort = cloneExecutionEffort(current.ExecutionEffort)
		}
	}
	conv.mu.Unlock()
	return executionTurn(turn)
}

// A saved override must belong to an admitted follow-up on the effective
// provider/model. Native steering cannot apply it, nor can a fallback inherit
// a primary route's setting. Old turns without an override remain valid.
func validateExecutionEffort(turn Turn) error {
	if turn.ExecutionEffort == nil {
		return nil
	}
	effort := *turn.ExecutionEffort
	if !ownAgentTurn(turn) || !utf8.ValidString(effort) || len(effort) > 32 || strings.TrimSpace(effort) != effort {
		return fmt.Errorf("invalid execution effort")
	}
	route := executionRoute(turn)
	for i := len(turn.Steering) - 1; i >= 0; i-- {
		input := turn.Steering[i].Route
		if input != nil && input.Provider == route.Provider && input.Model == route.Model {
			if input.Effort == effort {
				return nil
			}
		}
	}
	return fmt.Errorf("execution effort has no matching admitted follow-up")
}
