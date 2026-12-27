// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/config"
	"github.com/quardexus/multidex/internal/stackmanager"
)

func (s *Server) mcpPermissions() config.MCPPermissions {
	if s == nil {
		return config.MCPPermissions{}
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg.MCPPermissions()
}
func (s *Server) mcpPermissionAllowed(group string) bool { return s.mcpPermissions().Allows(group) }
func (s *Server) mcpAnyPermission() bool {
	permissions := s.mcpPermissions()
	for _, group := range []string{"read", "development", "app_api", "app_ui", "install", "main_agent", "host_control", "maintenance"} {
		if permissions.Allows(group) {
			return true
		}
	}
	return false
}
func (s *Server) requireMCPWorkflowPermission() *agent.ToolError {
	if s.mcpAnyPermission() {
		return nil
	}
	return &agent.ToolError{Code: "permission_denied", Message: "All MCP permissions are disabled"}
}
func (s *Server) requireMCPPermission(group string) *agent.ToolError {
	if s.mcpPermissionAllowed(group) {
		return nil
	}
	return &agent.ToolError{Code: "permission_denied", Message: "MCP permission is disabled: " + group, Hint: "Enable this MCP permission in local Multidex settings."}
}
func mcpNativePermission(name string, args map[string]interface{}) string {
	switch name {
	case "apps.list", "apps.describe", "sources.versions", "sources.list", "sources.read", "sources.search", "stacks.list", "stacks.status", "stacks.resource", "projects.status":
		return "read"
	case "sources.open", "apps.stage", "apps.dependencies", "apps.build", "apps.build_status", "stacks.probe", "stacks.attach", "stacks.cancel", "projects.plan", "projects.configure":
		return "development"
	case "stacks.prepare", "stacks.register", "stacks.update", "stacks.import":
		return "install"
	case "stacks.preferences":
		return "host_control"
	case "stacks.remove":
		return "maintenance"
	case "apps.install":
		return "install"
	case "ui.windows", "ui.call":
		return "app_ui"
	case "apps.call":
		return "app_api"
	default:
		return mcpHostPermission(name, args)
	}
}

// mcpInstallsStacks need the group of development besides the one to install.
var mcpInstallsStacks = []string{"stacks.prepare", "stacks.register", "stacks.update", "stacks.import"}

// mcpBuildRunsProjectCode reports whether a build or dependency step runs project
// build scripts or native compiler hooks directly on the host.
func mcpBuildRunsProjectCode(spec stackmanager.BuildSpec) bool {
	if len(spec.Targets) > 0 && stackmanager.HasContainerTargets(spec.Targets) {
		hasNative := false
		for _, target := range spec.Targets {
			if !strings.HasPrefix(target, "docker-") {
				hasNative = true
				break
			}
		}
		if !hasNative {
			return false
		}
	}
	switch spec.ProviderID {
	case "multidex.dotnet", "multidex.rust", "multidex.cpp":
		return true
	case "multidex.jvm":
		return spec.ProfileID == "multidex.jvm/maven-http" || spec.ProfileID == "multidex.jvm/gradle-http"
	case "multidex.web", "multidex.node", "multidex.go", "multidex.python", "multidex.php":
		return false
	default:
		return spec.ProviderID != ""
	}
}

func (s *Server) authorizeMCPNative(name string, args map[string]interface{}) *agent.ToolError {
	group := mcpNativePermission(name, args)
	if group == "" {
		return &agent.ToolError{Code: "invalid_args", Message: "Unknown native MCP action"}
	}
	if denied := s.requireMCPPermission(group); denied != nil {
		return denied
	}
	if slices.Contains(mcpInstallsStacks, name) {
		if denied := s.requireMCPPermission("development"); denied != nil {
			return denied
		}
	}
	if name == "apps.call" {
		app, _ := args["app"].(string)
		tool, _ := args["tool"].(string)
		if !s.mcpCapabilityAdvertised(app, tool) {
			return &agent.ToolError{Code: "unsupported_capability", Message: "The exact capability is not advertised on this MCP connection"}
		}
	}
	return nil
}

// authorizeMCPPlexus asks for the group the same work needs on this device: a
// switched off group must not be reached through another device.
func (s *Server) authorizeMCPPlexus(tool string, in plexusCall) *agent.ToolError {
	group := "app_api"
	switch tool {
	case "look", "act":
		args := map[string]interface{}{}
		_ = json.Unmarshal(in.Args, &args)
		if group = mcpNativePermission(in.Tool, args); strings.HasPrefix(in.Tool, "schedules.") {
			group = "main_agent"
		}
		if in.Tool == plexusToolApps {
			group = "read"
		}
		if group == "" {
			return &agent.ToolError{Code: "invalid_args", Message: "This tool is not available on other devices"}
		}
		if slices.Contains(mcpInstallsStacks, in.Tool) {
			if denied := s.requireMCPPermission("development"); denied != nil {
				return denied
			}
		}
	case "send_app":
		group = "install"
	case "give_task", "cancel_task":
		group = "main_agent"
	}
	return s.requireMCPPermission(group)
}

func (s *Server) mcpBusAuthorization(app, tool string) *appbus.CallError {
	if denied := s.requireMCPPermission("app_api"); denied != nil {
		return &appbus.CallError{Code: denied.Code, Message: denied.Message, Hint: denied.Hint}
	}
	if !s.mcpCapabilityAdvertised(app, tool) {
		return &appbus.CallError{Code: "unsupported_capability", Message: "The exact capability is not advertised on this MCP connection"}
	}
	return nil
}
func (s *Server) mcpToolAllowed(alias string) bool {
	switch alias {
	case "instructions__read":
		return s.mcpPermissionAllowed("read")
	case "development__status", "development__workspace", "development__wait", "development__cancel", "development__list":
		return s.mcpAnyPermission()
	case "development__call":
		for _, name := range mcpNativeDevelopmentNames {
			if s.mcpNativeToolVisible(name) {
				return true
			}
		}
		return false
	}
	if name, ok := mcpNativeDevelopmentName(alias); ok {
		return s.mcpNativeToolVisible(name)
	}
	return false
}
func (s *Server) mcpNativeToolVisible(name string) bool {
	if slices.Contains(mcpInstallsStacks, name) {
		return s.mcpPermissionAllowed("development") && s.mcpPermissionAllowed("install")
	}
	if name == "host.call" {
		return s.mcpPermissionAllowed("host_control") || s.mcpPermissionAllowed("maintenance")
	}
	return s.mcpPermissionAllowed(mcpNativePermission(name, nil))
}
func (s *Server) mcpFilteredRootTools() []map[string]interface{} {
	out := []map[string]interface{}{}
	for _, tool := range mcpRootTools() {
		if !s.mcpToolAllowed(tool["name"].(string)) {
			continue
		}
		if tool["name"] == "development__call" {
			actions := []interface{}{}
			for _, name := range mcpNativeDevelopmentNames {
				if s.mcpNativeToolVisible(name) {
					actions = append(actions, name)
				}
			}
			tool["inputSchema"].(map[string]interface{})["properties"].(map[string]interface{})["tool"].(map[string]interface{})["enum"] = actions
		}
		if tool["name"] == "host__call" {
			input := tool["inputSchema"].(map[string]interface{})
			props := input["properties"].(map[string]interface{})
			action := props["action"].(map[string]interface{})
			actions := []interface{}{}
			schemas := map[string]interface{}{}
			originalSchemas, _ := input["action_schemas"].(map[string]interface{})
			for _, candidate := range action["enum"].([]interface{}) {
				if s.mcpPermissionAllowed(mcpHostPermission("host.call", map[string]interface{}{"action": candidate})) {
					actions = append(actions, candidate)
					if name, ok := candidate.(string); ok {
						schemas[name] = originalSchemas[name]
					}
				}
			}
			action["enum"] = actions
			input["action_schemas"] = schemas
		}
		out = append(out, tool)
	}
	return out
}
