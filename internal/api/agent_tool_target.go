// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/appcontract"
)

// ResolveTool names what a call would reach, prepared the way Call and the bus
// prepare it, and runs nothing.
func (h *agentToolHost) ResolveTool(scope agent.CallScope, request agent.ToolRequest) (agent.ToolTarget, bool) {
	contract, supported := agent.ToolContractForMode(request.Name, scope.Mode)
	if h == nil || h.bus == nil || !supported {
		return agent.ToolTarget{}, false
	}
	args, err := agentActionArgs(contract, normalizeAgentActionRawArgs(scope.Mode, request.Name, request.Args))
	if err != nil {
		receipt := agentToolInputFailure(scope.Mode, request.Name, contract, err)
		target := agent.ToolTarget{Tool: request.Name, Invalid: &receipt}
		// The model can correct a malformed call only if it learns what is wrong,
		// so its target is still looked up.
		var called struct {
			App        string `json:"app"`
			Tool       string `json:"tool"`
			Capability string `json:"capability"`
		}
		if request.Name == "apps.call" {
			_ = json.Unmarshal(request.Args, &called)
			if called.Tool == "" {
				called.Tool = called.Capability
			}
			target, _, known := h.moduleTarget(called.App, called.Tool)
			target.Invalid = &receipt
			return target, known
		}
		return target, true
	}
	if request.Name != "apps.call" {
		raw, err := json.Marshal(args)
		return agent.ToolTarget{Tool: request.Name, Args: raw}, err == nil
	}
	app, _ := args["app"].(string)
	tool, _ := args["tool"].(string)
	target, view, known := h.moduleTarget(app, tool)
	if !known {
		return agent.ToolTarget{}, false
	}
	target.Args, target.Invalid = capabilityArgs(view, args["args"])
	return target, true
}

func (h *agentToolHost) moduleTarget(app, tool string) (agent.ToolTarget, appbus.CapabilityView, bool) {
	if !agentLocalAppName(app) || tool == "" {
		return agent.ToolTarget{}, appbus.CapabilityView{}, false
	}
	identity := h.bus.TargetIdentity(app) // before the contract, so a replaced module is noticed
	view, known := h.bus.Registry().Capability(app, tool)
	title := view.Tool.Title
	if title == "" {
		title = view.Tool.Name
	}
	return agent.ToolTarget{App: app, Tool: view.Tool.Name, Title: title, SideEffects: view.Tool.SideEffects, Confirm: view.Tool.Confirm, Consequence: view.Tool.Consequence, Identity: identity}, view, known
}

// capabilityArgs fills in the defaults of the capability, as the bus does.
func capabilityArgs(view appbus.CapabilityView, value interface{}) (json.RawMessage, *agent.ToolReceipt) {
	given, _ := value.(map[string]interface{})
	normalized, err := appcontract.ApplyDefaultsAndValidate(view.Tool.Input, given)
	if err == nil {
		if normalized == nil {
			normalized = map[string]interface{}{}
		}
		var raw json.RawMessage
		if raw, err = json.Marshal(normalized); err == nil && len(raw) <= appbus.MaxArgsBytes {
			return raw, nil
		}
		if err == nil {
			receipt := agentToolFailure("args_too_large", fmt.Sprintf("arguments exceed %d KB", appbus.MaxArgsBytes>>10))
			return nil, &receipt
		}
	}
	receipt := agentToolFailure("invalid_args", err.Error())
	var validation *appcontract.ValidationError
	if errors.As(err, &validation) {
		receipt.Error.Message, receipt.Error.SchemaPath = validation.Message, validation.SchemaPath
	}
	receipt.Error.Hint = "fix the arguments to match apps.describe"
	return nil, &receipt
}
