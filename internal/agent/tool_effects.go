// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

const (
	effectFree        = "free" // stays inside the conversation: no permission is needed
	effectRead        = "read"
	effectWrite       = "write"
	effectDestructive = "destructive"
	effectByAction    = "by_action"     // ui.call: its action decides
	effectByModule    = "by_capability" // apps.call: the module's capability decides
)

// hostToolEffects says what each tool of the host does, for tool policies. A tool
// missing here is refused under a policy. Recovery asks toolStepMayMutate instead.
var hostToolEffects = map[string]string{
	"activity.set":      effectFree,
	"context.optimize":  effectFree,
	"context.status":    effectFree,
	"file.read":         effectFree,
	"history.read":      effectFree,
	"history.search":    effectFree,
	"instructions.read": effectFree,
	"plan.update":       effectFree,
	"results.read":      effectFree,
	"user.ask":          effectFree,

	"apps.build":        effectWrite,
	"apps.build_status": effectRead,
	"apps.call":         effectByModule,
	"apps.dependencies": effectWrite, // runs the project's own build logic
	"apps.describe":     effectRead,
	"apps.install":      effectWrite,
	"apps.list":         effectRead,
	"apps.stage":        effectWrite,

	"memory.get":            effectRead,
	"memory.history.delete": effectWrite, // the saved chat keeps the original
	"memory.history.edit":   effectWrite,
	"memory.history.read":   effectRead,
	"memory.history.search": effectRead,
	"memory.lessons":        effectRead,
	"memory.provenance":     effectRead,
	"memory.read":           effectRead,
	"memory.recall":         effectRead, // asks a model, changes no note
	"memory.record":         effectWrite,
	"memory.search":         effectRead,
	"memory.status":         effectRead,
	"memory.tree":           effectRead,

	"projects.configure": effectWrite,
	"projects.plan":      effectWrite, // saves the plan that a build uses
	"projects.status":    effectRead,

	"schedules.list":   effectRead,
	"schedules.put":    effectWrite,
	"schedules.remove": effectDestructive,

	"sources.list":     effectRead,
	"sources.open":     effectWrite, // saves a snapshot of the module
	"sources.read":     effectRead,
	"sources.search":   effectRead,
	"sources.versions": effectRead,

	"stacks.attach":      effectWrite,
	"stacks.cancel":      effectWrite,
	"stacks.import":      effectWrite,
	"stacks.list":        effectRead,
	"stacks.preferences": effectWrite,
	"stacks.prepare":     effectWrite,
	"stacks.probe":       effectWrite, // runs the tools it finds
	"stacks.register":    effectWrite,
	"stacks.remove":      effectDestructive,
	"stacks.resource":    effectRead,
	"stacks.status":      effectRead,
	"stacks.update":      effectWrite,

	"ui.call":    effectByAction,
	"ui.windows": effectRead,

	"workers.get":   effectRead,
	"workers.list":  effectRead,
	"workers.read":  effectRead,
	"workers.start": effectWrite,
	"workers.wait":  effectRead,
}

func hostToolEffect(name string, args json.RawMessage) string {
	effect := hostToolEffects[name]
	if effect != effectByAction {
		return effect
	}
	if uiActionReads(args) {
		return effectRead
	}
	return effectWrite
}

func uiActionReads(raw json.RawMessage) bool {
	var args struct {
		Action string `json:"action"`
	}
	if json.Unmarshal(raw, &args) != nil {
		return false
	}
	switch args.Action {
	case "snapshot", "query", "wait_for":
		return true
	}
	return false
}

func alwaysAllowedTools() []string {
	names := []string{}
	for _, name := range slices.Sorted(maps.Keys(hostToolEffects)) {
		if hostToolEffects[name] == effectFree {
			names = append(names, name)
		}
	}
	return names
}

// HostTool describes one tool of the host to an owner who chooses permissions.
type HostTool struct {
	Tool        string `json:"tool"`
	Description string `json:"description"`
	Reads       bool   `json:"reads"`             // a wildcard permission covers it
	Depends     bool   `json:"depends,omitempty"` // Reads is decided per call
	Always      bool   `json:"always"`
}

// HostTools lists the host tools a policy of the current mode can name. apps.call
// is left out: a module call is named by its module and capability.
func HostTools() []HostTool {
	tools := []HostTool{}
	for _, name := range toolNamesForMode(memoryAutoToolsMode) {
		effect := hostToolEffects[name]
		if effect == effectByModule {
			continue
		}
		tools = append(tools, HostTool{Tool: name, Description: hostToolSummary(name), Reads: effect == effectRead || effect == effectFree,
			Depends: effect == effectByAction, Always: effect == effectFree})
	}
	return tools
}

const toolSummaryRunes = 200

// hostToolSummary is the first sentence of a tool's own description.
func hostToolSummary(name string) string {
	contract, _ := ToolContractForMode(name, memoryAutoToolsMode)
	var descriptor struct {
		Description string `json:"description"`
	}
	_ = json.Unmarshal(contract, &descriptor)
	text := strings.Join(strings.Fields(descriptor.Description), " ")
	if at := strings.Index(text, ". "); at >= 0 {
		text = text[:at+1]
	}
	if runes := []rune(text); len(runes) > toolSummaryRunes {
		text = string(runes[:toolSummaryRunes-1]) + "…"
	}
	return text
}
