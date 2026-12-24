// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/stackmanager"
)

func (s *Server) agentStackTool(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, name string, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	raw, err := json.Marshal(args)
	if err != nil {
		return agentToolInputFailure(scope.Mode, name, contract, err)
	}
	// Decode before admitting effects; schema maps with dynamic keys still
	// require typed values, and nested provider descriptors reject unknown keys.
	decode := func(dst any) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		return d.Decode(dst)
	}
	var request stackmanager.Request
	var plan stackmanager.PlanRequest
	var configure stackmanager.ConfigureRequest
	var preferences struct {
		Revision uint64            `json:"expected_revision"`
		Defaults map[string]string `json:"defaults"`
	}
	var operation struct {
		ID string `json:"operation_id"`
	}
	var status struct {
		Ref string `json:"plan_ref"`
	}
	var resource struct {
		ProviderID      string `json:"provider_id"`
		ProviderVersion string `json:"provider_version"`
		ProfileID       string `json:"profile_id"`
		Kind            string `json:"kind"`
	}
	switch name {
	case "stacks.resource":
		err = decode(&resource)
	case "projects.plan":
		err = decode(&plan)
	case "projects.configure":
		err = decode(&configure)
	case "projects.status":
		err = decode(&status)
	case "stacks.preferences":
		err = decode(&preferences)
	case "stacks.status", "stacks.cancel":
		err = decode(&operation)
	case "stacks.list":
	default:
		err = decode(&request)
	}
	if err != nil {
		return agentToolInputFailure(scope.Mode, name, contract, err)
	}
	manager, err := s.developmentStackManager()
	if err != nil {
		return agentToolFailure("host_unavailable", err.Error())
	}
	callID := "local:" + scope.TurnID + ":" + scope.StepID
	if err := commit(agent.ToolIntent{CallID: callID, Capability: name, Args: raw, Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error())
	}
	if err := ctx.Err(); err != nil {
		r := agentToolFailure("cancelled", err.Error())
		r.CallID = callID
		return r
	}
	digest := sha256.Sum256([]byte(scope.TurnID + "\x00" + scope.StepID))
	requestID := "native-" + hex.EncodeToString(digest[:])
	owner := scope.SessionID
	var result any
	switch name {
	case "stacks.resource":
		var data []byte
		data, err = manager.ProviderResource(ctx, resource.ProviderID, resource.ProviderVersion, resource.Kind, resource.ProfileID)
		result = map[string]any{"provider_id": resource.ProviderID, "provider_version": resource.ProviderVersion, "profile_id": resource.ProfileID, "kind": resource.Kind, "content": string(data)}
	case "stacks.import":
		origin := "main_agent"
		if strings.HasPrefix(owner, "mcp/") {
			origin = "external_agent"
		}
		result, err = startProviderPackageImport(ctx, manager, owner, requestID, request.PackagePath, request.ExpectedVersion, origin)
	case "stacks.list":
		result, err = manager.Catalog(owner)
	case "stacks.status":
		result, err = manager.Operation(owner, operation.ID)
	case "stacks.cancel":
		result, err = manager.Cancel(owner, operation.ID)
	case "stacks.preferences":
		var revision uint64
		revision, err = manager.SetDefaults(preferences.Revision, preferences.Defaults)
		result = map[string]any{"revision": revision}
	case "projects.plan":
		plan.BaseTargets, plan.BaseInterfaces = packageTargets(ctx, workspace, owner, plan.BaseRef), packageInterfaces(ctx, workspace, owner, plan.BaseRef)
		result, err = planReceipt(manager.Plan(ctx, owner, requestID, plan))
	case "projects.configure":
		result, err = planReceipt(manager.Configure(ctx, owner, configure))
	case "projects.status":
		result, err = planReceipt(manager.PlanStatus(owner, status.Ref))
	case "stacks.probe", "stacks.attach", "stacks.prepare", "stacks.remove", "stacks.register", "stacks.update":
		request.Action = strings.TrimPrefix(name, "stacks.")
		if request.Action == "register" {
			request.Action = "register_provider"
		}
		if request.Action == "update" {
			request.Action = "update_provider"
		}
		request.RequestID = requestID
		request.Origin = "main_agent"
		if strings.HasPrefix(owner, "mcp/") {
			request.Origin = "external_agent"
		}
		result, err = manager.Start(ctx, owner, request)
	default:
		return agentToolFailure("unknown_tool", "Unknown environment action")
	}
	var receipt agent.ToolReceipt
	if err == nil {
		receipt = agentToolResult(result)
	} else {
		receipt = agentToolFailure("environment_failed", err.Error())
		var failure *stackmanager.Failure
		if errors.As(err, &failure) {
			receipt.Error.Code = failure.Code
			receipt.Error.Retryable = failure.Retryable
		}
		if scope.Mode == "tools/8" && name == "projects.plan" && receipt.Error.Code == "invalid_target" && receipt.Error.Hint == "" {
			receipt.Error.Hint = "Omit preserve_targets when keeping or rebuilding targets on this host; use preserve_targets only to retain prebuilt binaries for other OSes alongside at least one target built on this host."
		}
		// Typed rejections prove no new dispatch. Unclassified persistence errors
		// after intent cannot prove whether a mutation was committed.
		if failure == nil && name != "stacks.list" && name != "stacks.status" && name != "stacks.resource" && name != "projects.status" {
			receipt.MayHaveExecuted = true
		}
	}
	receipt.CallID = callID
	return receipt
}

// packageTargets returns the exact platforms of a saved package; an older format records none.
func packageTargets(ctx context.Context, workspace *appbuild.Workspace, owner, ref string) []string {
	if workspace == nil || ref == "" {
		return nil
	}
	base, err := workspace.Load(ctx, owner, ref)
	switch {
	case err != nil:
		return nil
	case base.BuildSpec != nil && len(base.BuildSpec.Targets) > 0:
		return base.BuildSpec.Targets
	case base.Manifest.Compatibility != nil:
		return base.Manifest.Compatibility.Targets
	}
	return nil
}

// packageInterfaces returns what a saved package offers its user; a background service offers nothing.
func packageInterfaces(ctx context.Context, workspace *appbuild.Workspace, owner, ref string) []string {
	if workspace == nil || ref == "" {
		return nil
	}
	base, err := workspace.Load(ctx, owner, ref)
	if err != nil {
		return nil
	}
	var out []string
	if base.Manifest.Frontend {
		out = append(out, stackmanager.InterfaceGUI)
	}
	if base.Manifest.Console != nil && base.Manifest.Console.Interactive() {
		out = append(out, stackmanager.InterfaceCLI)
	}
	return out
}

// readyPlanReceipt is a ready plan with the host's next step: the instruction
// topics to read, in order, before staging (agent.PlanNextTopics).
type readyPlanReceipt struct {
	stackmanager.PlanView
	NextTopics []string `json:"next_topics"`
	NextStep   string   `json:"next_step"`
}

// pendingPlanReceipt is a plan that still waits for choices, with the host's
// next step: the exact projects.configure call that answers them
// (agent.PlanConfigureCall), or, when a choice has no option, how to get one.
// It names no topics; those come with the ready plan.
type pendingPlanReceipt struct {
	stackmanager.PlanView
	NextCall json.RawMessage `json:"next_call,omitempty"`
	NextStep string          `json:"next_step"`
}

func planReceipt(view stackmanager.PlanView, err error) (any, error) {
	if err != nil {
		return view, err
	}
	switch view.State {
	case "ready":
		return readyPlanReceipt{PlanView: view, NextTopics: agent.PlanNextTopics(view.Spec.BaseRef, view.Spec.ProviderID, view.Spec.Backend, view.API, view.Spec.HasInterface(stackmanager.InterfaceCLI)), NextStep: agent.PlanNextStep}, nil
	case "input_required":
		choices := make([]agent.PlanChoice, 0, len(view.Choices))
		for _, choice := range view.Choices {
			choices = append(choices, agent.PlanChoice{ID: choice.ID, Multiple: choice.Multiple, Options: len(choice.Options)})
		}
		receipt := pendingPlanReceipt{PlanView: view, NextCall: agent.PlanConfigureCall(view.PlanRef, view.Revision, choices), NextStep: agent.PlanChoicesStep}
		if receipt.NextCall == nil {
			receipt.NextStep = agent.PlanNoOptionStep
		}
		// The guidance never costs a stack card its chat preview: a receipt
		// that fits it without the guidance is returned without it rather than
		// lose the card and the turn's pause on it.
		if planReceiptFits(view) && !planReceiptFits(receipt) {
			return view, nil
		}
		return receipt, nil
	}
	return view, nil
}

func planReceiptFits(receipt any) bool {
	raw, err := json.Marshal(receipt)
	return err == nil && len(raw) <= agent.PlanReceiptPreviewBytes
}
