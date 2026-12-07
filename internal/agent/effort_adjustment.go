// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"fmt"

	"github.com/quardexus/multidex/internal/agent/subagents"
)

const activeTurnEffortLocked = "active_turn_effort_locked"

// EffortAdjustment records a confirmed native input whose running call kept
// its effort. It never changes the original request or the conversation route.
type EffortAdjustment struct {
	Requested string `json:"requested"`
	Applied   string `json:"applied"`
	Reason    string `json:"reason"`
	Provider  string `json:"provider"`
}

func cloneEffortAdjustment(value *EffortAdjustment) *EffortAdjustment {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func projectEffortAdjustments(conv *conversation, turn *Turn) {
	if turn.Revision <= conv.durable && conv.storageError == "" {
		return
	}
	for i := range turn.Steering {
		turn.Steering[i].EffortAdjustment = nil
	}
}

func validateEffortAdjustment(value *EffortAdjustment, route *FallbackRoute) error {
	if value == nil {
		return nil
	}
	if route == nil || value.Reason != activeTurnEffortLocked || value.Requested == value.Applied ||
		subagents.ProviderMode(value.Provider) != subagents.External ||
		value.Provider != route.Provider || value.Requested != route.Effort ||
		ValidateFallbackRoute(&FallbackRoute{Provider: value.Provider, Effort: value.Applied}) != nil ||
		ValidateFallbackRoute(route) != nil {
		return fmt.Errorf("invalid native effort adjustment")
	}
	return nil
}
