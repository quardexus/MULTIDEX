// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/installer"
)

// App-building host shared by release and development builds. Persisted
// session modes stay pinned; the dispatcher enforces their tool surface.
type agentDevelopmentTools struct {
	server         *Server
	workspace      *appbuild.Workspace
	workspaceError error
}

func newAgentDevelopmentToolHost(s *Server) agent.ToolHost {
	if s == nil || s.appBus == nil {
		return nil
	}
	development := &agentDevelopmentTools{server: s}
	if s.securityDir == "" {
		development.workspaceError = errors.New("application artifact storage is not configured")
	} else {
		development.workspace, development.workspaceError = appbuild.Open(filepath.Join(s.securityDir, "app-builds"))
	}
	// A workspace problem does not disable conversation, discovery or DOM.
	return &agentToolHost{bus: s.appBus, development: development}
}

func (h *agentDevelopmentTools) call(ctx context.Context, scope agent.CallScope, name string, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if h == nil || h.server == nil {
		return agentToolFailure("host_unavailable", "development tools are not attached to this host")
	}
	switch name {
	case "stacks.list", "stacks.probe", "stacks.attach", "stacks.prepare", "stacks.status", "stacks.cancel", "stacks.remove", "stacks.preferences", "stacks.register", "stacks.update", "stacks.import", "stacks.resource", "projects.plan", "projects.configure", "projects.status":
		return h.server.agentStackTool(ctx, h.workspace, scope, name, args, contract, commit)
	case "schedules.list", "schedules.put", "schedules.remove":
		return h.server.agentScheduleTool(ctx, scope, name, args, contract, commit)
	case "sources.versions":
		return h.server.agentSourceVersions(ctx, scope, args, contract, commit)
	case "ui.windows":
		return agentUIWindows(ctx, h.server.getDebugUIBroker(), scope, contract, commit)
	case "ui.call":
		return agentUICall(ctx, h.server.getDebugUIBroker(), h.server.agentAppPublishedByInstance, scope, args, contract, commit)
	case "sources.open", "sources.list", "sources.read", "sources.search", "apps.stage", "apps.dependencies", "apps.build", "apps.build_status", "apps.install":
		if h.workspaceError != nil {
			return agentToolFailure("host_unavailable", h.workspaceError.Error())
		}
	default:
		return agentToolFailure("unknown_tool", "this host does not execute this core-owned tool")
	}
	switch name {
	case "sources.open":
		return h.server.agentSourcesOpen(ctx, h.workspace, scope, args, contract, commit)
	case "sources.list", "sources.read", "sources.search":
		return h.server.agentSourcesQuery(ctx, h.workspace, scope, name, args, contract, commit)
	case "apps.dependencies":
		return h.server.agentAppsDependencies(ctx, h.workspace, scope, args, contract, commit)
	case "apps.build":
		return h.server.agentAppsBuild(ctx, h.workspace, scope, args, contract, commit)
	case "apps.build_status":
		return h.server.agentAppsBuildStatus(ctx, h.workspace, scope, args, contract, commit)
	case "apps.stage":
		return h.server.agentAppsStage(ctx, h.workspace, scope, args, contract, commit)
	case "apps.install":
		return h.server.agentAppsInstall(ctx, h.workspace, scope, args, contract, commit)
	}
	return agentToolFailure("unknown_tool", "unknown development action")
}

// agentAppPublishedByInstance admits DOM writes only for apps whose protected
// activation receipt names this instance's publisher key, i.e. apps built on
// this machine. A missing or unverifiable receipt fails closed.
func (s *Server) agentAppPublishedByInstance(app string) bool {
	lineage, valid, err := s.validatedModuleActivationReceipt(app)
	return err == nil && valid && s.isInstanceAuthor(installer.SigResult{AuthorKey: lineage.AuthorKey})
}
