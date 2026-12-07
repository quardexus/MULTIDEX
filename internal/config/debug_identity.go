// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package config

import (
	"encoding/hex"
	"strings"
)

// ManagedDebugAppNamePrefix lets the test orchestrator carry a per-install
// debug identity in the long-standing app_name field. Using an existing field
// is deliberate: an older Multidex uses DisallowUnknownFields for its protected
// configuration and would reject a newly invented debug_identity key entirely.
const ManagedDebugAppNamePrefix = "Multidex Test Orchestrator "

// DebugIdentity returns the managed-install nonce encoded in AppName. Ordinary
// user installations return an empty identity and retain the legacy manual
// debug-port contract.
func (c *Config) DebugIdentity() string {
	if c == nil {
		return ""
	}
	appName := strings.TrimSpace(c.AppName)
	if !strings.HasPrefix(appName, ManagedDebugAppNamePrefix) {
		return ""
	}
	candidate := strings.TrimPrefix(appName, ManagedDebugAppNamePrefix)
	if len(candidate) != 64 {
		return ""
	}
	decoded, err := hex.DecodeString(candidate)
	if err != nil || len(decoded) != 32 {
		return ""
	}
	return strings.ToLower(candidate)
}
