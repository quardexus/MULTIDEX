// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package config

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// MCPPermissions is independent from application-to-application bus policy.
// All groups default on, but the listener remains disabled until its port is
// configured. Every explicitly saved permission remains authoritative.
type MCPPermissions struct {
	Read        bool `json:"read"`
	Development bool `json:"development"`
	AppAPI      bool `json:"app_api"`
	AppUI       bool `json:"app_ui"`
	Install     bool `json:"install"`
	MainAgent   bool `json:"main_agent"`
	HostControl bool `json:"host_control"`
	Maintenance bool `json:"maintenance"`
}

func DefaultMCPPermissions() MCPPermissions {
	return MCPPermissions{Read: true, Development: true, AppAPI: true, AppUI: true, Install: true, MainAgent: true, HostControl: true, Maintenance: true}
}

// UnmarshalJSON preserves the legacy API choice when a partial grouped policy
// does not specify app_api. An explicit grouped value takes precedence.
func (c *MCPConfig) UnmarshalJSON(data []byte) error {
	type plain MCPConfig
	next := plain(*c)
	if next.Enabled != nil {
		value := *next.Enabled
		next.Enabled = &value
	}
	if next.PublishFrameTools != nil {
		value := *next.PublishFrameTools
		next.PublishFrameTools = &value
	}
	if next.Permissions != nil {
		value := *next.Permissions
		next.Permissions = &value
	}
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if raw, exists := fields["permissions"]; exists && next.Permissions != nil && next.PublishFrameTools != nil {
		var groups map[string]json.RawMessage
		if err := json.Unmarshal(raw, &groups); err != nil {
			return err
		}
		if _, explicit := groups["app_api"]; !explicit {
			next.Permissions.AppAPI = *next.PublishFrameTools
		}
	}
	*c = MCPConfig(next)
	return nil
}

func (p MCPPermissions) Allows(group string) bool {
	switch group {
	case "read":
		return p.Read
	case "development":
		return p.Development
	case "app_api":
		return p.AppAPI
	case "app_ui":
		return p.AppUI
	case "install":
		return p.Install
	case "main_agent":
		return p.MainAgent
	case "host_control":
		return p.HostControl
	case "maintenance":
		return p.Maintenance
	default:
		return false
	}
}

// UnmarshalJSON preserves explicit false values while giving omitted groups
// their configured defaults when loading a partial configuration.
func (p *MCPPermissions) UnmarshalJSON(data []byte) error {
	type plain MCPPermissions
	defaults := plain(DefaultMCPPermissions())
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil {
		return fmt.Errorf("MCP permissions must be an object")
	}
	for key, raw := range fields {
		var value bool
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &value) != nil {
			return fmt.Errorf("MCP permission %s must be a boolean", key)
		}
	}
	if err := json.Unmarshal(data, &defaults); err != nil {
		return err
	}
	*p = MCPPermissions(defaults)
	return nil
}

func (c *Config) MCPPermissions() MCPPermissions {
	if c != nil && c.MCP.Permissions != nil {
		return *c.MCP.Permissions
	}
	permissions := DefaultMCPPermissions()
	// Preserve an earlier explicit opt-out. Once the grouped policy exists it
	// is authoritative, including an explicit app_api value of true.
	if c != nil && c.MCP.PublishFrameTools != nil {
		permissions.AppAPI = *c.MCP.PublishFrameTools
	}
	return permissions
}
