// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/quardexus/dexus/plexus"
	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/strictjson"
)

// Tools of the layer itself, next to the agent's own ones.
const (
	plexusToolPackage = "plexus.package" // describes an application the device can hand over
	plexusToolInstall = "plexus.install" // copies an application from another device and installs it
	plexusToolApps    = "apps.installed" // every installed application, also one without tools
)

// plexusReadTools change nothing on the device they run on.
var plexusReadTools = []string{"apps.list", "apps.describe", "apps.build_status", "sources.open", "sources.list", "sources.read", "sources.search",
	"sources.versions", "stacks.list", "stacks.status", "projects.plan", "projects.status", "schedules.list", "ui.windows", plexusToolApps, plexusToolPackage, plexusToolModels}

// plexusWriteTools and what they change. A build lives in the private
// workspace of whoever asked for it and touches nothing shared.
var plexusWriteTools = map[string]string{"apps.stage": "", "apps.dependencies": "", "apps.build": "", "projects.configure": "", "apps.install": "modules",
	"stacks.probe": "stacks", "stacks.attach": "stacks", "stacks.prepare": "stacks", "stacks.cancel": "stacks", "stacks.remove": "stacks", "stacks.preferences": "stacks",
	"stacks.register": "stacks", "stacks.update": "stacks", "stacks.import": "stacks", "stacks.resource": "stacks",
	"schedules.put": "schedules", "schedules.remove": "schedules", "ui.call": "ui"}

// plexusHost gives the peer-to-peer layer the tools of this Multidex.
type plexusHost struct {
	*plexusLayer
	self  plexus.NodeID
	ready chan struct{} // closed when the node is in place; orders of the last run come earlier
}

func (h *plexusHost) wait(ctx context.Context) *plexus.Node {
	select {
	case <-h.ready:
		return h.running()
	case <-ctx.Done():
		return nil
	}
}

type plexusToolArgs struct {
	App       string          `json:"app"`
	Tool      string          `json:"tool"`
	Action    string          `json:"action"`
	Arguments json.RawMessage `json:"arguments"`
	From      plexus.NodeID   `json:"from"`
	Version   string          `json:"version"`
	SHA256    string          `json:"sha256"`
	BuildRef  string          `json:"build_ref"`
	Session   string          `json:"session"`
	Target    string          `json:"target"`
}

// plexusArgs reads what decides about rights exactly as the tool will read it:
// a key counts only as it is written, and one that repeats is refused.
func plexusArgs(call plexus.Call) (a plexusToolArgs, err error) {
	if len(call.Args) == 0 {
		return a, nil
	}
	return a, plexusFields(call.Args, map[string]any{"app": &a.App, "tool": &a.Tool, "action": &a.Action, "arguments": &a.Arguments, "from": &a.From,
		"version": &a.Version, "sha256": &a.SHA256, "build_ref": &a.BuildRef, "session": &a.Session, "target": &a.Target})
}

func plexusFields(raw json.RawMessage, into map[string]any) error {
	var fields map[string]json.RawMessage
	if err := strictjson.Decode(raw, &fields); err != nil {
		return err
	}
	for key, value := range fields {
		if field := into[key]; field != nil {
			if err := json.Unmarshal(value, field); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
	}
	return nil
}

func validPackageSum(sum string) bool {
	raw, err := hex.DecodeString(sum)
	return err == nil && len(raw) == sha256.Size
}

// Plan implements plexus.Host.
func (h *plexusHost) Plan(on plexus.NodeID, call plexus.Call) (string, []string, error) {
	a, err := plexusArgs(call)
	if err != nil {
		return "", nil, err
	}
	if slices.Contains(plexusReadTools, call.Tool) {
		return plexus.EffectRead, nil, nil
	}
	if resource, ok := plexusWriteTools[call.Tool]; ok {
		if resource == "" {
			return plexus.EffectWrite, nil, nil
		}
		return plexus.EffectWrite, []string{resource}, nil
	}
	switch call.Tool {
	case plexusToolInstall:
		if !moduleNameRe.MatchString(a.App) || !validPackageSum(a.SHA256) || a.From == "" {
			return "", nil, errors.New("plexus.install needs app, from and sha256; use the send_app tool")
		}
		return plexus.EffectWrite, []string{"module:" + a.App}, nil
	case "apps.call":
		if a.App == "" || a.Tool == "" {
			return "", nil, errors.New("apps.call needs app and tool")
		}
		return h.planApp(on, a)
	case "host.call":
		return planHostCall(a)
	case "main_agent.call":
		action, ok := mcpHostActions(call.Tool)[a.Action]
		if !ok {
			return "", nil, fmt.Errorf("unknown action %q of main_agent.call", a.Action)
		}
		if action.read {
			return plexus.EffectRead, nil, nil
		}
		return plexus.EffectWrite, nil, nil
	}
	return "", nil, fmt.Errorf("tool %q is not available on other devices", call.Tool)
}

func (h *plexusHost) planApp(on plexus.NodeID, a plexusToolArgs) (string, []string, error) {
	resource := []string{"app:" + a.App}
	if on != h.self {
		return plexus.EffectWrite, resource, nil // only that device knows its applications
	}
	if a.App == "plexus" {
		return "", nil, errors.New("one device does not act through another one's Plexus; address the device directly")
	}
	view, ok := h.s.appBus.Registry().Capability(a.App, a.Tool)
	if !ok {
		return "", nil, fmt.Errorf("%s has no capability %q; call apps.describe for this application on the same device", a.App, a.Tool)
	}
	switch {
	case view.Tool.SideEffects == "destructive" || view.Tool.Confirm:
		return plexus.EffectDestructive, resource, nil
	case view.Tool.SideEffects == "read":
		return plexus.EffectRead, resource, nil
	}
	return plexus.EffectWrite, resource, nil
}

func planHostCall(a plexusToolArgs) (string, []string, error) {
	action, ok := mcpHostActions("host.call")[a.Action]
	if !ok {
		return "", nil, fmt.Errorf("unknown action %q of host.call", a.Action)
	}
	if action.read {
		return plexus.EffectRead, nil, nil
	}
	if strings.HasPrefix(a.Action, "modules.") {
		app := ""
		if err := plexusFields(a.Arguments, map[string]any{"app": &app}); err != nil || !moduleNameRe.MatchString(app) {
			return "", nil, errors.New("an exact installed module is required")
		}
		return plexus.EffectWrite, []string{"module:" + app}, nil
	}
	return plexus.EffectDestructive, []string{"host"}, nil // settings, update and shutdown can cut the device off
}

// Look implements plexus.Host.
func (h *plexusHost) Look(_ context.Context, resource string) string {
	kind, name, _ := strings.Cut(resource, ":")
	switch kind {
	case "module":
		return h.moduleRevision(name)
	case "schedules":
		sum := sha256.Sum256(h.s.plexusScheduleIdentity())
		return hex.EncodeToString(sum[:8])
	}
	return ""
}

func (h *plexusHost) moduleRevision(name string) string {
	if h.s.moduleLineages == nil {
		return ""
	}
	receipt, ok := h.s.moduleLineages.entry(name)
	switch {
	case ok && receipt.Tombstoned:
		return "removed " + receipt.OriginID // not the state before the installation
	case !ok || receipt.Revision == "":
		return "absent"
	}
	return receipt.Revision
}

// plexusScheduleIdentity is what people and agents set, without run times.
func (s *Server) plexusScheduleIdentity() []byte {
	items := s.plexusSchedules()
	for k := range items {
		item := &items[k]
		item.NextRun, item.LastRun, item.LastState, item.Exhausted = nil, nil, "", false
	}
	raw, _ := json.Marshal(items)
	return raw
}

// Done implements plexus.Host.
func (h *plexusHost) Done(_ context.Context, call plexus.Call) int {
	a, err := plexusArgs(call)
	if err != nil {
		return plexus.CannotTell
	}
	if call.Tool == plexusToolInstall && h.s.moduleLineages != nil {
		receipt, ok := h.s.moduleLineages.entry(a.App)
		if ok && !receipt.Tombstoned && strings.EqualFold(receipt.PackageDigest, a.SHA256) {
			return plexus.Happened
		}
		return plexus.NotHappened
	}
	if call.Tool != "host.call" || a.Action != "modules.start" && a.Action != "modules.stop" {
		return plexus.CannotTell
	}
	app := ""
	_ = plexusFields(a.Arguments, map[string]any{"app": &app})
	for _, m := range h.s.dexus.ListModules() {
		if m.Name == app {
			if (m.Status == "running" || m.Status == "starting") == (a.Action == "modules.start") {
				return plexus.Happened
			}
			return plexus.NotHappened
		}
	}
	return plexus.CannotTell
}

// scope is the private workspace of whoever asks. A task keeps it when
// another device takes the task over.
func plexusScope(by plexus.Caller) agent.CallScope {
	owner := by.Task
	if owner == "" {
		owner = string(by.Node) + "\n" + by.Agent
	}
	sum := sha256.Sum256([]byte(by.Contour + "\n" + owner))
	step := by.Intent
	if step == "" {
		step = randomSessionID()
	}
	return agent.CallScope{SessionID: "plexus/" + hex.EncodeToString(sum[:16]), TurnID: "plexus", StepID: step, Mode: "tools/8"}
}

// Execute implements plexus.Host.
func (h *plexusHost) Execute(ctx context.Context, by plexus.Caller, call plexus.Call) plexus.Outcome {
	switch call.Tool {
	case plexusToolPackage:
		return h.exports.describe(ctx, h.self, by, call)
	case plexusToolModels:
		return h.offers.models(ctx, by, call)
	case plexusToolInstall:
		return h.exports.install(ctx, h.wait(ctx), by, call)
	case plexusToolApps:
		return h.installedApps()
	}
	return plexusOutcome(h.tool(ctx, plexusScope(by), call))
}

func (h *plexusHost) tool(ctx context.Context, scope agent.CallScope, call plexus.Call) agent.ToolReceipt {
	accept := func(agent.ToolIntent) error { return nil } // the order is already in the journal
	if call.Tool == "host.call" || call.Tool == "main_agent.call" {
		var args map[string]interface{}
		if err := json.Unmarshal(call.Args, &args); err != nil {
			return agentToolFailure("invalid_args", err.Error())
		}
		receipt, _ := h.s.executeHostOperation(ctx, scope, call.Tool, args, accept, func(string) *agent.ToolError { return nil })
		return receipt
	}
	host := h.tools()
	if host == nil {
		return agentToolFailure("host_unavailable", "the tools of this device are not ready")
	}
	if strings.HasPrefix(call.Tool, "schedules.") {
		// A schedule lives in a conversation: here in the one kept for the other devices.
		planner, err := h.carriers.planner(call.Tool == "schedules.put")
		if err != nil {
			return agentToolFailure("schedule_failed", err.Error())
		}
		if planner == "" {
			return agentToolResult(map[string]any{"schedules": []any{}, "removed": false})
		}
		scope.SessionID = planner
		if call.Tool == "schedules.put" {
			call.Args = h.plannedRoute(planner, call.Args)
		}
	}
	request := agent.ToolRequest{Name: call.Tool, Args: call.Args}
	if len(request.Args) == 0 {
		request.Args = json.RawMessage(`{}`)
	}
	receipt := host.Call(ctx, scope, request, accept)
	plan := plexusPlan(receipt)
	if plan == nil {
		return receipt
	}
	// The second signature of the contour stands for the click on this device.
	if err := h.s.appBus.DecidePlan(plan.PlanID, true); err != nil {
		return agentToolFailure("not_approved", err.Error())
	}
	var args map[string]interface{}
	if err := json.Unmarshal(request.Args, &args); err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	args["plan_id"] = plan.PlanID
	request.Args, _ = json.Marshal(args)
	return host.Call(ctx, scope, request, accept)
}

// plannedRoute gives a new schedule the model its owner uses in the chat: the
// conversation it lives in has none of its own.
func (h *plexusHost) plannedRoute(planner string, raw json.RawMessage) json.RawMessage {
	var args map[string]any
	if json.Unmarshal(raw, &args) != nil || args["provider"] != nil {
		return raw
	}
	jobs, err := h.s.agentSchedules.list(planner)
	current, unknown := h.s.currentProviderRoute()
	if err != nil || unknown != nil || current.Provider == "" || slices.ContainsFunc(jobs, func(job agentSchedule) bool { return job.ID == args["id"] }) {
		return raw
	}
	args["provider"], args["model"], args["effort"] = current.Provider, current.Model, current.Effort
	if with, err := json.Marshal(args); err == nil {
		return with
	}
	return raw
}

func plexusPlan(receipt agent.ToolReceipt) *appbus.Plan {
	if receipt.Error == nil || receipt.Error.Code != "confirm_required" {
		return nil
	}
	var result struct {
		Plan *appbus.Plan `json:"plan"`
	}
	if json.Unmarshal(receipt.Result, &result) != nil || result.Plan == nil || result.Plan.PlanID == "" {
		return nil
	}
	return result.Plan
}

// plexusUnknown are the failures after which nobody can say whether the
// action happened.
var plexusUnknown = []string{"timeout", "cancelled", "install_unknown", "process_restart", "transport_error", "outcome_unknown", "target_unreachable", "native_response_invalid",
	"invalid_response", "result_too_large", "ui_unknown", "identity_changed"}

func plexusOutcome(receipt agent.ToolReceipt) plexus.Outcome {
	out := plexus.Outcome{Result: receipt.Result}
	if receipt.OK {
		return out
	}
	out.Error = "the device refused the call"
	if e := receipt.Error; e != nil {
		out.Error = e.Code + ": " + e.Message
		if e.Hint != "" {
			out.Error += " (" + e.Hint + ")"
		}
		out.Unknown = receipt.MayHaveExecuted && (slices.Contains(plexusUnknown, e.Code) || strings.HasPrefix(e.Message, appbus.UnusableResult))
	}
	out.Changed = receipt.MayHaveExecuted
	return out
}

// installedApps lists what can be copied to another device.
func (h *plexusHost) installedApps() plexus.Outcome {
	type installed struct {
		App     string `json:"app"`
		Title   string `json:"title"`
		Version string `json:"version"`
	}
	apps := []installed{}
	for _, m := range h.s.dexus.ListModules() {
		if manifest, err := h.s.readInstalledManifest(m.Name); err == nil {
			apps = append(apps, installed{m.Name, cmp.Or(manifest.DisplayName, m.Name), manifest.Version})
		}
	}
	slices.SortFunc(apps, func(a, b installed) int { return strings.Compare(a.App, b.App) })
	raw, err := json.Marshal(map[string]any{"apps": apps})
	if err != nil {
		return plexus.Outcome{Error: err.Error()}
	}
	return plexus.Outcome{Result: raw}
}

// CanCarry implements plexus.Host.
func (h *plexusHost) CanCarry(task plexus.Task) bool {
	_, ok := h.offers.route(task.Rule, h.s.plexusLimits(task.Kind))
	return ok
}

// Carry implements plexus.Host.
func (h *plexusHost) Carry(ctx context.Context, run *plexus.Run) { h.carriers.carry(ctx, run) }

// Infer implements plexus.Host.
func (h *plexusHost) Infer(ctx context.Context, by plexus.Caller, request json.RawMessage, emit func(string)) (json.RawMessage, error) {
	return h.offers.answer(ctx, by, request, emit)
}

// Blob implements plexus.Host.
func (h *plexusHost) Blob(_ context.Context, _ plexus.Caller, name string) (plexus.Blob, error) {
	return h.exports.open(name)
}

// Changed implements plexus.Host.
func (h *plexusHost) Changed(contour string) {
	h.offers.changed()
	h.s.bus.Publish("plexus_changed", map[string]string{"contour": contour})
}
