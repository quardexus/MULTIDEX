// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
)

// Activity is chosen by the model. It never grants tool permissions or changes
// reasoning settings. A successful durable activity.set receipt selects it.
type Activity struct {
	Mode   string `json:"mode"`
	Branch string `json:"branch,omitempty"`
}

const activityToolCatalogueJSON = `[{"tool":"activity.set","description":"Set the activity on first selection or when it changes; do not repeat it each reply. Use only mode: answer, control, build.create or build.edit. Does not grant permissions.","input":{"type":"object","properties":{"mode":{"type":"string","enum":["answer","control","build.create","build.edit"]}},"required":["mode"],"additionalProperties":false}}]`

const activitySystemRules = `
Choose the conversation's activity yourself with activity.set before the first answer/action and when the activity changes. It is always the first call of an activity: a new app starts with activity.set build.create, then projects.plan (app-authoring order below). It persists across replies; do not repeat an unchanged selection. Use exactly one argument, mode: answer means answering, control means operating an existing app, build.create means making a new app, build.edit means changing an existing app. Do not include branch. This current contract supersedes older activity.set examples in history. Respect an attached edit target by choosing build.edit for app changes. This label does not grant permissions, disable tools or change thinking. If the user prohibits tools, respect that and do not call even this tool.
Example: {"type":"tool_call","tool":"activity.set","args":{"mode":"build.create"}}
`

func activityFromMode(mode string) (Activity, error) {
	switch mode {
	case "answer", "control":
		return Activity{Mode: mode}, nil
	case "build.create":
		return Activity{Mode: "build", Branch: "create"}, nil
	case "build.edit":
		return Activity{Mode: "build", Branch: "edit"}, nil
	}
	return Activity{}, fmt.Errorf("activity mode must be answer, control, build.create or build.edit")
}

func validateActivity(activity Activity) error {
	switch activity.Mode {
	case "answer", "control":
		if activity.Branch == "" {
			return nil
		}
	case "build":
		if activity.Branch == "create" || activity.Branch == "edit" {
			return nil
		}
	}
	return fmt.Errorf("activity requires answer/control without branch, or build with branch create/edit")
}

func cloneActivity(activity *Activity) *Activity {
	if activity == nil {
		return nil
	}
	copy := *activity
	// Preserve the presentation shape of saved turns and 0.7.31 receipts.
	// New tool receipts use the single dotted mode; no history is rewritten.
	if copy.Branch == "" {
		if selected, err := activityFromMode(copy.Mode); err == nil {
			copy = selected
		}
	}
	if validateActivity(copy) != nil {
		return nil
	}
	return &copy
}

func turnActivity(turn Turn) *Activity {
	activity := cloneActivity(turn.Activity)
	for _, step := range turn.Steps {
		if step.Request == nil || step.Request.Name != "activity.set" || step.Intent == nil || step.Intent.Capability != "activity.set" ||
			step.State != "completed" || step.Receipt == nil || !step.Receipt.OK || step.Receipt.MayHaveExecuted {
			continue
		}
		var selected Activity
		if json.Unmarshal(step.Receipt.Result, &selected) == nil {
			if normalized := cloneActivity(&selected); normalized != nil {
				activity = normalized
			}
		}
	}
	return activity
}

func (s *Service) validateActivitySelection(conv *conversation, raw json.RawMessage) error {
	var selected Activity
	if err := json.Unmarshal(raw, &selected); err != nil {
		return err
	}
	activity, err := activityFromMode(selected.Mode)
	if err != nil {
		return err
	}
	conv.mu.Lock()
	bound := conv.meta.EditTarget != nil
	conv.mu.Unlock()
	if bound && activity.Mode == "build" && activity.Branch != "edit" {
		return fmt.Errorf("this conversation has an attached edit target; select build.edit")
	}
	return nil
}
