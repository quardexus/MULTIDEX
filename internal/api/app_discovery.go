// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/appbus"
)

func (s *Server) describeApps(ctx context.Context, tool string, args map[string]interface{}) (interface{}, error) {
	if s.appRegistry == nil || s.appBus == nil {
		return nil, fmt.Errorf("application capability bus is disabled")
	}
	switch tool {
	case "apps.list":
		query, _ := args["query"].(string)
		query = strings.ToLower(strings.TrimSpace(query))
		items := make([]map[string]interface{}, 0)
		for _, entry := range s.appRegistry.List() {
			if entry.API == nil {
				continue
			}
			if query != "" && !strings.Contains(strings.ToLower(entry.Name+" "+entry.Title), query) {
				continue
			}
			availableTools := 0
			availableSkills := 0
			reason := ""
			var blockedDependency *appbus.BlockedDependency
			transports := map[string]bool{}
			for _, tool := range entry.API.Tools {
				view, _ := s.appRegistry.Capability(entry.Name, tool.Name)
				transports[tool.Transport] = true
				if view.Available {
					availableTools++
				} else if reason == "" {
					reason = view.Reason
					blockedDependency = view.BlockedDependency
				}
			}
			for _, skill := range entry.API.Skills {
				view, _ := s.appRegistry.Capability(entry.Name, skill.Name)
				transports["skill"] = true
				if view.Available {
					availableSkills++
				} else if reason == "" {
					reason = view.Reason
					blockedDependency = view.BlockedDependency
				}
			}
			item := map[string]interface{}{
				"app": entry.Name, "title": entry.Title, "version": entry.Version,
				"signed":      entry.Signed,
				"tools_count": len(entry.API.Tools), "skills_count": len(entry.API.Skills),
				"capabilities_count":     len(entry.API.Tools) + len(entry.API.Skills),
				"available_capabilities": availableTools + availableSkills,
				"available_tools":        availableTools, "available_skills": availableSkills,
				"transports": sortedBoolKeys(transports), "reason": reason,
			}
			if blockedDependency != nil {
				item["blocked_dependency"] = blockedDependency
			}
			items = append(items, item)
		}
		for _, remote := range s.listRemoteApps(ctx) {
			if query != "" && !strings.Contains(strings.ToLower(remote.Peer+":"+remote.App.Name+" "+remote.App.Title), query) {
				continue
			}
			items = append(items, map[string]interface{}{
				"app":   remote.Peer + ":" + remote.App.Name,
				"title": remote.App.Title, "version": remote.App.Version,
				"signed": remote.App.Signed, "remote": true,
				"tools_count": len(remote.App.API.Tools),
			})
		}
		sort.Slice(items, func(i, j int) bool {
			left, _ := items[i]["app"].(string)
			right, _ := items[j]["app"].(string)
			return left < right
		})
		return map[string]interface{}{"apps": items}, nil
	case "apps.describe":
		name, _ := args["app"].(string)
		if peerAlias, appName, remote := strings.Cut(strings.TrimSpace(name), ":"); remote {
			for _, candidate := range s.listRemoteApps(ctx) {
				if strings.EqualFold(candidate.Peer, peerAlias) && candidate.App.Name == appName {
					return describeRemoteApp(candidate), nil
				}
			}
			return map[string]interface{}{"ok": false, "error": map[string]interface{}{
				"code": "unknown_target", "message": "remote application is unavailable or not exported", "retryable": false,
			}}, nil
		}
		entry, ok := s.appRegistry.Describe(strings.TrimSpace(name))
		if !ok || entry.API == nil {
			return map[string]interface{}{"ok": false, "error": map[string]interface{}{
				"code": "unknown_target", "message": "application is not registered", "retryable": false,
			}}, nil
		}
		tools := make([]map[string]interface{}, 0, len(entry.API.Tools))
		for _, tool := range entry.API.Tools {
			view, _ := s.appRegistry.Tool(entry.Name, tool.Name)
			tools = append(tools, map[string]interface{}{
				"kind": "tool",
				"tool": entry.Name + "." + tool.Name,
				"name": tool.Name, "title": tool.Title, "description": tool.Description,
				"input": tool.Input, "output": tool.Output, "side_effects": tool.SideEffects,
				"confirm": tool.Confirm, "require_grant": tool.RequireGrant,
				"dry_run": tool.DryRun, "deterministic": tool.Deterministic,
				"timeout_ms": tool.TimeoutMS, "consequence": tool.Consequence,
				"examples": tool.Examples, "errors": tool.Errors,
				"available": view.Available, "reason": view.Reason,
			})
		}
		skills := make([]map[string]interface{}, 0, len(entry.API.Skills))
		for _, skill := range entry.API.Skills {
			view, _ := s.appRegistry.Capability(entry.Name, skill.Name)
			item := map[string]interface{}{
				"kind": "skill",
				"tool": entry.Name + "." + skill.Name,
				"name": skill.Name, "title": skill.Title, "description": skill.Description,
				"input": skill.Input, "output": skill.Output,
				"side_effects": view.Tool.SideEffects,
				"confirm":      view.Tool.Confirm, "require_grant": skill.RequireGrant,
				"dry_run": view.Tool.DryRun, "deterministic": view.Tool.Deterministic,
				"idempotent": view.Tool.Idempotent,
				"timeout_ms": skill.TimeoutMS, "consequence": skill.Consequence,
				"steps": skill.Steps, "result": skill.Result,
				"available": view.Available, "reason": view.Reason,
			}
			if view.BlockedDependency != nil {
				item["blocked_dependency"] = view.BlockedDependency
			}
			skills = append(skills, item)
		}
		return map[string]interface{}{
			"app": entry.Name, "title": entry.Title, "version": entry.Version,
			"signed":    entry.Signed,
			"transport": entry.API.Transport, "tools": tools, "skills": skills, "events": entry.API.Events,
		}, nil
	}
	return nil, fmt.Errorf("unknown app discovery operation %q", tool)
}
func describeRemoteApp(remote remoteApp) map[string]interface{} {
	tools := make([]map[string]interface{}, 0, len(remote.App.API.Tools))
	for _, tool := range remote.App.API.Tools {
		tools = append(tools, map[string]interface{}{
			"tool": remote.Peer + ":" + remote.App.Name + "." + tool.Name,
			"name": tool.Name, "title": tool.Title, "description": tool.Description,
			"input": tool.Input, "output": tool.Output, "side_effects": tool.SideEffects,
			"confirm": tool.Confirm, "require_grant": tool.RequireGrant,
			"dry_run": tool.DryRun, "deterministic": tool.Deterministic,
			"timeout_ms": tool.TimeoutMS, "consequence": tool.Consequence,
		})
	}
	return map[string]interface{}{
		"app": remote.Peer + ":" + remote.App.Name, "peer": remote.Peer,
		"title": remote.App.Title, "version": remote.App.Version,
		"signed": remote.App.Signed, "remote": true,
		"transport": remote.App.API.Transport, "tools": tools, "events": remote.App.API.Events,
	}
}

func sortedBoolKeys(values map[string]bool) []string {
	out := make([]string, 0, len(values))
	for key := range values {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
