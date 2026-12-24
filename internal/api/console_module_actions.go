// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/consoleui"
)

// The person at the terminal has the rights of the graphical shell.
const consolePrincipal = "ui:shell"

func (workspace *consoleWorkspace) ModuleSummaries(ctx context.Context) (map[string]consoleui.ModuleSummary, error) {
	s := workspace.server
	summaries := map[string]consoleui.ModuleSummary{}
	for _, module := range s.dexus.ListModules() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		summary := consoleui.ModuleSummary{Version: module.Version}
		if s.appRegistry != nil {
			if entry, ok := s.appRegistry.Describe(module.Name); ok {
				summary.Title, summary.Description, summary.Type = entry.Title, entry.Description, entry.PackageType
			}
			summary.Actions = len(workspace.moduleActions(module.Name))
		}
		summary.BuiltAt, summary.InstalledAt = s.installedModuleDates(module.Name, module.Version)
		summaries[module.Name] = summary
	}
	return summaries, nil
}

func (workspace *consoleWorkspace) ModuleActions(_ context.Context, name string) ([]consoleui.ModuleAction, error) {
	if workspace.server.appRegistry == nil {
		return nil, nil
	}
	if entry, ok := workspace.server.appRegistry.Describe(name); ok && entry.APIError != "" {
		return nil, errors.New(entry.APIError)
	}
	return workspace.moduleActions(name), nil
}

func (workspace *consoleWorkspace) moduleActions(name string) []consoleui.ModuleAction {
	registry := workspace.server.appRegistry
	entry, ok := registry.Describe(name)
	if !ok || entry.API == nil {
		return nil
	}
	actions := []consoleui.ModuleAction{}
	for _, capability := range agentCapabilityNames(entry) {
		view, ok := registry.Capability(name, capability)
		if !ok || view.Tool.Deprecated {
			continue
		}
		actions = append(actions, consoleui.ModuleAction{
			Name: capability, Title: agentIndexTitle(firstNonEmpty(view.Tool.Title, capability)), Description: view.Tool.Description,
			Effects: view.Tool.SideEffects, Input: view.Tool.Input,
			NeedsWindow: view.Tool.Transport == "frame" && !view.Available,
		})
	}
	return actions
}

func (workspace *consoleWorkspace) RunModuleAction(ctx context.Context, call consoleui.ModuleActionCall) (consoleui.ModuleActionResult, error) {
	bus := workspace.server.appBus
	if bus == nil {
		return consoleui.ModuleActionResult{}, errors.New("app bus is disabled")
	}
	// The bus checks values as JSON brings them; large numbers stay exact.
	raw, err := json.Marshal(call.Args)
	if err != nil {
		return consoleui.ModuleActionResult{}, err
	}
	args := map[string]interface{}{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil {
		return consoleui.ModuleActionResult{}, err
	}
	if args == nil {
		args = map[string]interface{}{}
	}
	response := bus.Call(ctx, consolePrincipal, appbus.CallRequest{
		To: call.Module, Tool: call.Action, Args: args, Meta: appbus.CallMeta{PlanID: call.PlanID},
	})
	if response.OK {
		return consoleui.ModuleActionResult{Value: response.Result, Elapsed: time.Duration(response.ElapsedMS) * time.Millisecond}, nil
	}
	if response.Error == nil {
		return consoleui.ModuleActionResult{}, errors.New("the module gave no answer")
	}
	if response.Error.Code == "confirm_required" && response.Plan != nil {
		return consoleui.ModuleActionResult{PlanID: response.Plan.PlanID, Consequence: response.Plan.Consequence}, nil
	}
	message := response.Error.Message
	if response.Error.SchemaPath != "" {
		message += " (" + response.Error.SchemaPath + ")"
	}
	if response.Error.Hint != "" {
		message += "\n" + response.Error.Hint
	}
	return consoleui.ModuleActionResult{}, errors.New(message)
}

func (workspace *consoleWorkspace) DecideModuleAction(_ context.Context, planID string, allow bool) error {
	if workspace.server.appBus == nil {
		return errors.New("app bus is disabled")
	}
	return workspace.server.appBus.DecidePlan(planID, allow)
}

var _ consoleui.ModuleActionsWorkspace = (*consoleWorkspace)(nil)
