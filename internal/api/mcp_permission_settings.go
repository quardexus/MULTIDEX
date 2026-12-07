// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"fmt"

	"github.com/quardexus/multidex/internal/config"
)

// applyMCPPermissionSettings validates the whole patch before changing any
// live settings. An omitted permission keeps its current effective value.
func applyMCPPermissionSettings(current config.MCPPermissions, raw interface{}) (config.MCPPermissions, error) {
	fields, ok := raw.(map[string]interface{})
	if !ok {
		return current, fmt.Errorf("mcp_permissions must be an object")
	}
	updated := current
	for key, rawValue := range fields {
		value, ok := rawValue.(bool)
		if !ok {
			return current, fmt.Errorf("mcp_permissions.%s must be a boolean", key)
		}
		switch key {
		case "read":
			updated.Read = value
		case "development":
			updated.Development = value
		case "app_api":
			updated.AppAPI = value
		case "app_ui":
			updated.AppUI = value
		case "install":
			updated.Install = value
		case "main_agent":
			updated.MainAgent = value
		case "host_control":
			updated.HostControl = value
		case "maintenance":
			updated.Maintenance = value
		default:
			return current, fmt.Errorf("unknown MCP permission: %s", key)
		}
	}
	return updated, nil
}
