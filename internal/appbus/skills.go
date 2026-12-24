// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/quardexus/multidex/internal/appcontract"
)

// CapabilityView is the common callable surface. Physical application
// handlers remain tools; a platform-executed skill is projected to the same
// input/output/effects shape without pretending its module has type "tool".
type CapabilityView struct {
	App               string             `json:"app"`
	Kind              string             `json:"kind"`
	Tool              appcontract.Tool   `json:"contract"`
	Skill             *appcontract.Skill `json:"skill,omitempty"`
	Available         bool               `json:"available"`
	Reason            string             `json:"reason,omitempty"`
	BlockedDependency *BlockedDependency `json:"blocked_dependency,omitempty"`
}

// BlockedDependency identifies the unavailable leaf of a declarative skill.
// It is diagnostic metadata, not authorization or an instruction to start it.
type BlockedDependency struct {
	App        string `json:"app"`
	Capability string `json:"capability"`
	Reason     string `json:"reason"`
}

// Capability resolves either a physical tool handler or a declarative skill.
// Skill steps may target capabilities owned by modules of any semantic type.
func (r *Registry) Capability(app, name string) (CapabilityView, bool) {
	return r.resolveCapability(app, name, map[string]bool{}, 0)
}

func (r *Registry) resolveCapability(app, name string, stack map[string]bool, depth int) (CapabilityView, bool) {
	if tool, ok := r.Tool(app, name); ok {
		return CapabilityView{
			App: app, Kind: "tool", Tool: tool.Tool,
			Available: tool.Available, Reason: tool.Reason,
		}, true
	}
	entry, ok := r.Describe(app)
	if !ok || entry.API == nil {
		return CapabilityView{}, false
	}
	var skill *appcontract.Skill
	for i := range entry.API.Skills {
		if entry.API.Skills[i].Name == name {
			copy := entry.API.Skills[i]
			skill = &copy
			break
		}
	}
	if skill == nil {
		return CapabilityView{}, false
	}
	view := CapabilityView{
		App: app, Kind: "skill", Skill: skill, Available: true,
		Tool: appcontract.Tool{
			Name: skill.Name, Title: skill.Title, Description: skill.Description,
			Input: skill.Input, Output: skill.Output, SideEffects: skill.SideEffects,
			Confirm: skill.Confirm, RequireGrant: skill.RequireGrant,
			TimeoutMS: skill.TimeoutMS, Transport: "skill",
			Consequence: skill.Consequence, Since: skill.Since, Deprecated: skill.Deprecated,
		},
	}
	key := app + "." + name
	if depth >= 4 {
		view.Available = false
		view.Reason = "skill_depth_exceeded"
		return view, true
	}
	if stack[key] {
		view.Available = false
		view.Reason = "skill_cycle"
		return view, true
	}
	nextStack := make(map[string]bool, len(stack)+1)
	for candidate, active := range stack {
		nextStack[candidate] = active
	}
	nextStack[key] = true

	allIdempotent := true
	allDeterministic := true
	allDryRun := true
	requiresConfirmation := skill.Confirm
	actualEffects := "read"
	for _, step := range skill.Steps {
		if step.App != app && !r.AllowedByDeclaration(app, step.App, step.Capability) {
			view.Available = false
			view.Reason = "skill_dependency_undeclared"
			view.BlockedDependency = &BlockedDependency{App: step.App, Capability: step.Capability, Reason: view.Reason}
			return view, true
		}
		dependency, found := r.resolveCapability(step.App, step.Capability, nextStack, depth+1)
		if !found {
			view.Available = false
			view.Reason = "skill_dependency_missing"
			view.BlockedDependency = &BlockedDependency{App: step.App, Capability: step.Capability, Reason: view.Reason}
			return view, true
		}
		if capabilityEffectRank(dependency.Tool.SideEffects) > capabilityEffectRank(actualEffects) {
			actualEffects = dependency.Tool.SideEffects
		}
		if !dependency.Tool.Idempotent && dependency.Tool.SideEffects != "read" {
			allIdempotent = false
		}
		if !dependency.Tool.Deterministic {
			allDeterministic = false
		}
		if !dependency.Tool.DryRun {
			allDryRun = false
		}
		requiresConfirmation = requiresConfirmation || dependency.Tool.Confirm
		if !dependency.Available && !r.CanStartCapability(step.App, dependency) {
			view.Available = false
			view.Reason = dependency.Reason
			if view.Reason == "" {
				view.Reason = "skill_dependency_unavailable"
			}
			view.BlockedDependency = dependency.BlockedDependency
			if view.BlockedDependency == nil {
				view.BlockedDependency = &BlockedDependency{App: step.App, Capability: step.Capability, Reason: view.Reason}
			}
			return view, true
		}
	}
	if capabilityEffectRank(actualEffects) > capabilityEffectRank(skill.SideEffects) {
		view.Available = false
		view.Reason = "skill_effect_mismatch"
		return view, true
	}
	if actualEffects != "read" && !allIdempotent {
		// The first runtime deliberately has no compensation language. Requiring
		// idempotent mutating steps makes a retry after a later failure safe.
		view.Available = false
		view.Reason = "skill_non_idempotent_step"
		return view, true
	}
	view.Tool.Idempotent = allIdempotent
	view.Tool.Deterministic = allDeterministic
	view.Tool.DryRun = allDryRun
	view.Tool.Confirm = requiresConfirmation
	return view, true
}

// CanStartCapability is a passive projection of lifecycle support. Actual
// readiness remains Available=false until the exact handler can accept a call.
func (r *Registry) CanStartCapability(app string, capability CapabilityView) bool {
	if capability.Kind != "tool" || r.IsVirtual(app) {
		return false
	}
	r.mu.RLock()
	prepare := r.prepareTargets
	r.mu.RUnlock()
	entry, ok := r.Describe(app)
	if !ok || entry.API == nil {
		return false
	}
	if capability.Tool.Transport == "http" && capability.Reason == "not_running" {
		return prepare
	}
	return capability.Tool.Transport == "frame" && capability.Reason == "app_not_open" &&
		(prepare || entry.API.Background || entry.API.StartOnCall)
}

func capabilityEffectRank(effect string) int {
	switch effect {
	case "read":
		return 0
	case "write":
		return 1
	default:
		return 2
	}
}

// executeSkill runs a validated declarative workflow. Every component call
// goes back through Bus.Call, so grants, declared uses, schema checks,
// idempotency and journaling remain identical to direct capability calls.
func (b *Bus) executeSkill(
	ctx context.Context,
	principal, owner string,
	skill appcontract.Skill,
	request CallRequest,
	traceID string,
) (response CallResponse) {
	executed := false
	defer func() { response.MayHaveExecuted = response.MayHaveExecuted || executed }()
	stepResults := make(map[string]interface{}, len(skill.Steps))
	var lastResult interface{}
	rootPrincipal := request.Meta.skillRootPrincipal
	if rootPrincipal == "" {
		rootPrincipal = principal
	}
	dedupBase := strings.TrimSpace(request.Meta.DedupKey)
	if dedupBase == "" {
		dedupBase = randomID("skill") // a trace may span several calls of this skill
	}
	maxEffects := skill.SideEffects
	if inherited := request.Meta.skillMaxEffects; inherited != "" &&
		capabilityEffectRank(inherited) < capabilityEffectRank(maxEffects) {
		maxEffects = inherited
	}

	for _, step := range skill.Steps {
		resolved, err := resolveSkillTemplate(step.Args, request.Args, stepResults)
		if err != nil {
			return failure(
				"skill_mapping_error",
				fmt.Sprintf("skill step %q could not map its arguments", step.ID),
				"$.steps."+step.ID+".args",
				"repair the skill declaration: "+sanitizeAuthorText(err.Error()),
			)
		}
		args, ok := resolved.(map[string]interface{})
		if !ok {
			return failure(
				"skill_mapping_error",
				fmt.Sprintf("skill step %q arguments are not an object", step.ID),
				"$.steps."+step.ID+".args",
				"repair the skill declaration so step arguments are a JSON object",
			)
		}
		child := b.Call(ctx, "app:"+owner, CallRequest{
			To:            step.App,
			Tool:          step.Capability,
			Args:          args,
			BeforeExecute: request.BeforeExecute,
			Meta: CallMeta{
				TraceID:            traceID,
				DedupKey:           dedupBase + ":" + step.ID,
				CallDepth:          request.Meta.CallDepth + 1,
				DryRun:             request.Meta.DryRun,
				skillApproved:      request.Meta.skillApproved,
				skillMaxEffects:    maxEffects,
				skillRootPrincipal: rootPrincipal,
				mcpAuthorization:   request.Meta.mcpAuthorization,
			},
		})
		executed = executed || child.MayHaveExecuted
		if !child.OK {
			code := "tool_error"
			retryable := false
			detail := ""
			if child.Error != nil {
				code = child.Error.Code
				retryable = child.Error.Retryable
				detail = sanitizeAuthorText(child.Error.Message)
			}
			message := fmt.Sprintf("skill step %q failed with %s", step.ID, sanitizeAuthorText(code))
			if detail != "" {
				message += fmt.Sprintf(" (%s.%s): %s", step.App, step.Capability, detail)
			}
			if runes := []rune(message); len(runes) > 512 {
				message = string(runes[:512])
			}
			response := failure(
				"skill_step_failed",
				message,
				"$.steps."+step.ID,
				"inspect the component capability and retry only when its contract permits",
			)
			response.Error.Retryable = retryable
			return response
		}
		stepResults[step.ID] = child.Result
		lastResult = child.Result
	}

	if skill.Result == nil {
		return CallResponse{OK: true, Result: lastResult}
	}
	result, err := resolveSkillTemplate(skill.Result, request.Args, stepResults)
	if err != nil {
		return failure(
			"skill_mapping_error",
			"skill result could not be assembled",
			"$.result",
			"repair the skill result mapping: "+sanitizeAuthorText(err.Error()),
		)
	}
	return CallResponse{OK: true, Result: result}
}

func resolveSkillTemplate(template interface{}, input map[string]interface{}, steps map[string]interface{}) (interface{}, error) {
	switch current := template.(type) {
	case map[string]interface{}:
		if len(current) == 1 {
			if raw, ok := current["$from"]; ok {
				ref, ok := raw.(string)
				if !ok {
					return nil, fmt.Errorf("$from must be a string")
				}
				return resolveSkillReference(ref, input, steps)
			}
		}
		out := make(map[string]interface{}, len(current))
		for key, child := range current {
			resolved, err := resolveSkillTemplate(child, input, steps)
			if err != nil {
				return nil, err
			}
			out[key] = resolved
		}
		return out, nil
	case []interface{}:
		out := make([]interface{}, len(current))
		for i, child := range current {
			resolved, err := resolveSkillTemplate(child, input, steps)
			if err != nil {
				return nil, err
			}
			out[i] = resolved
		}
		return out, nil
	default:
		return cloneSkillValue(current), nil
	}
}

func resolveSkillReference(reference string, input map[string]interface{}, steps map[string]interface{}) (interface{}, error) {
	parts := strings.Split(strings.TrimPrefix(reference, "$"), ".")
	if len(parts) == 0 {
		return nil, fmt.Errorf("empty skill reference")
	}
	var current interface{}
	switch parts[0] {
	case "input":
		current = input
		parts = parts[1:]
	case "steps":
		if len(parts) < 3 || parts[2] != "result" {
			return nil, fmt.Errorf("invalid step reference %q", reference)
		}
		step, ok := steps[parts[1]]
		if !ok {
			return nil, fmt.Errorf("step %q has no result", parts[1])
		}
		current = step
		parts = parts[3:]
	default:
		return nil, fmt.Errorf("invalid skill reference %q", reference)
	}
	for _, part := range parts {
		object, ok := current.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("reference %q traverses a non-object at %q", reference, part)
		}
		current, ok = object[part]
		if !ok {
			return nil, fmt.Errorf("reference %q cannot find %q", reference, part)
		}
	}
	return cloneSkillValue(current), nil
}

func cloneSkillValue(value interface{}) interface{} {
	raw, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var cloned interface{}
	if json.Unmarshal(raw, &cloned) != nil {
		return value
	}
	return cloned
}
