// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package modulekind defines the semantic kind carried by a .qbox manifest.
// It belongs to Multidex rather than Dexus: Dexus launches modules, while
// Multidex decides how those modules are presented and exposed to agents.
package modulekind

import (
	"fmt"
	"strings"
)

const (
	App   = "app"
	Tool  = "tool"
	Skill = "skill"
)

// Normalize preserves valid kinds and maps an omitted kind to app for
// backwards compatibility with every package published before this field
// existed. Invalid non-empty values are not normalized; callers that ingest
// untrusted metadata must call Validate first.
func Normalize(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return App
	}
	return value
}

func Validate(value string) error {
	switch Normalize(value) {
	case App, Tool, Skill:
		return nil
	default:
		return fmt.Errorf("invalid module type %q (allowed: app, tool, skill)", value)
	}
}

// DefaultGroup returns the system group that corresponds to a semantic kind.
func DefaultGroup(value string) string {
	switch Normalize(value) {
	case Tool:
		return "tools"
	case Skill:
		return "skills"
	default:
		return "apps"
	}
}
