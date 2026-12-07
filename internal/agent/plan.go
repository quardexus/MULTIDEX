// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"
)

type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}
type PlanUpdate struct {
	Steps       []PlanStep `json:"steps"`
	Explanation string     `json:"explanation,omitempty"`
}
type Plan struct {
	PlanUpdate
	TurnID    string    `json:"turn_id"`
	StepID    string    `json:"step_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

func validatePlan(raw json.RawMessage) (PlanUpdate, error) {
	var plan PlanUpdate
	if len(raw) > 64<<10 {
		return plan, fmt.Errorf("plan exceeds 64 KiB")
	}
	if err := decodeMemoryJSON(raw, &plan); err != nil {
		return plan, err
	}
	if plan.Steps == nil || len(plan.Steps) > 128 || len(plan.Explanation) > 4096 || !utf8.ValidString(plan.Explanation) {
		return plan, fmt.Errorf("plan requires at most 128 steps and bounded explanation")
	}
	running := 0
	for _, step := range plan.Steps {
		if strings.TrimSpace(step.Step) == "" || len(step.Step) > 1600 || !utf8.ValidString(step.Step) {
			return plan, fmt.Errorf("plan step requires bounded nonempty text")
		}
		switch step.Status {
		case "pending", "completed":
		case "in_progress":
			running++
		default:
			return plan, fmt.Errorf("invalid plan status")
		}
	}
	if running > 1 {
		return plan, fmt.Errorf("at most one plan step can be in_progress")
	}
	return plan, nil
}

// The successful durable tool receipt is the only plan authority. A pending
// intent, streaming model text, or failed save cannot publish a new plan.
func projectPlan(turns []Turn, durable uint64) *Plan {
	for ti := len(turns) - 1; ti >= 0; ti-- {
		turn := turns[ti]
		for si := len(turn.Steps) - 1; si >= 0; si-- {
			step := turn.Steps[si]
			if step.Request == nil || step.Request.Name != "plan.update" || step.Intent == nil || step.Intent.Capability != "plan.update" || step.State != "completed" || step.Revision == 0 || step.Revision > durable || step.Receipt == nil || !step.Receipt.OK || step.Receipt.MayHaveExecuted || step.FinishedAt == nil {
				continue
			}
			value, err := validatePlan(step.Receipt.Result)
			if err != nil {
				continue
			}
			intent, err := validatePlan(step.Intent.Args)
			if err != nil || !reflect.DeepEqual(value, intent) {
				continue
			}
			return &Plan{PlanUpdate: value, TurnID: turn.ID, StepID: step.ID, UpdatedAt: *step.FinishedAt}
		}
	}
	return nil
}
