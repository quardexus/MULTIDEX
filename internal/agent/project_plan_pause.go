// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "encoding/json"

type projectPlanReceipt struct {
	State string `json:"state"`
	Spec  struct {
		ProfileID string `json:"profile_id"`
		Backend   bool   `json:"backend"`
		BaseRef   string `json:"base_ref"`
	} `json:"spec"`
	Choices []struct {
		ID      string `json:"id"`
		Options []struct {
			ID string `json:"id"`
		} `json:"options"`
	} `json:"choices"`
	Recommendation *struct {
		Mode      string `json:"mode"`
		PrimaryID string `json:"primary_id"`
	} `json:"recommendation"`
}

func decodeProjectPlanStep(step ToolStep) (projectPlanReceipt, bool) {
	if step.Request == nil || step.Request.Name != "projects.plan" || step.State != "completed" ||
		step.Receipt == nil || !step.Receipt.OK || step.Receipt.Error != nil || step.Receipt.MayHaveExecuted ||
		len(step.Receipt.Result) == 0 {
		return projectPlanReceipt{}, false
	}
	var plan projectPlanReceipt
	if json.Unmarshal(step.Receipt.Result, &plan) != nil {
		return projectPlanReceipt{}, false
	}
	return plan, true
}

// projectPlanActivity infers the build activity label for a completed
// projects.plan call so new-app creation does not burn a separate turn on
// activity.set before displaying the stack choice card.
func projectPlanActivity(step ToolStep) *Activity {
	plan, ok := decodeProjectPlanStep(step)
	if !ok {
		return nil
	}
	if plan.Spec.BaseRef != "" {
		return &Activity{Mode: "build", Branch: "edit"}
	}
	return &Activity{Mode: "build", Branch: "create"}
}

// shouldPauseForProjectPlan reports whether a completed projects.plan receipt
// can immediately finish the current turn and present the interactive Build
// choices / stack recommendation card without spending an extra model turn.
// Explicit backend profile calls (no recommendation, profile_id already bound)
// continue in the same turn so single-turn scripted builds stay compatible.
func shouldPauseForProjectPlan(step ToolStep) bool {
	plan, ok := decodeProjectPlanStep(step)
	if !ok || len(step.Receipt.Result) > planReceiptBytes || plan.State != "input_required" {
		return false
	}
	change := plan.Spec.BaseRef != ""
	if !change && plan.Spec.ProfileID != "" && (plan.Spec.Backend || plan.Recommendation == nil) {
		return false
	}
	for _, choice := range plan.Choices {
		// The platforms of an existing app are the user's to choose; the agent settles the rest of a change.
		if len(choice.Options) > 0 && (!change || choice.ID == "targets") {
			return true
		}
	}
	return false
}

func turnEndedOnProjectPlanChoice(turn Turn) bool {
	if len(turn.Steps) == 0 {
		return false
	}
	return shouldPauseForProjectPlan(turn.Steps[len(turn.Steps)-1])
}
