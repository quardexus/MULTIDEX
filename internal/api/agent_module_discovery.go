// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"strings"

	"github.com/quardexus/multidex/internal/appbus"
)

const agentCapabilityPreviewLimit = 2

// Search author metadata as data, never as a permission or a request to run it.
// Keep the legacy name/title-only search and offsets in tools/1-7 unchanged.
func agentModuleMatches(entry appbus.App, query string) bool {
	if query == "" || discoveryTextMatches(query, entry.Name+" "+entry.Title, entry.PackageType, entry.Description) {
		return true
	}
	if entry.API != nil {
		for _, tool := range entry.API.Tools {
			if discoveryTextMatches(query, tool.Name, tool.Title, tool.Description) {
				return true
			}
		}
		for _, skill := range entry.API.Skills {
			if discoveryTextMatches(query, skill.Name, skill.Title, skill.Description) {
				return true
			}
		}
	}
	return false
}

func discoveryTextMatches(query string, values ...string) bool {
	for _, value := range values {
		if strings.Contains(strings.ToLower(value), query) {
			return true
		}
	}
	return false
}

func agentDiscoverySummary(value string, limit int) string {
	// One compact line, clipped only in indexes. Exact contracts remain whole.
	runes := []rune(strings.Join(strings.Fields(value), " "))
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return string(runes)
}

func (h *agentToolHost) moduleDiscoveryPreview(views []appbus.CapabilityView, query string) []map[string]interface{} {
	// Prefer capabilities explaining a query match; stable order otherwise.
	ordered := make([]appbus.CapabilityView, 0, len(views))
	if query != "" {
		for _, view := range views {
			if discoveryTextMatches(query, view.Tool.Name, view.Tool.Title, view.Tool.Description) {
				ordered = append(ordered, view)
			}
		}
	}
	for _, view := range views {
		if query == "" || !discoveryTextMatches(query, view.Tool.Name, view.Tool.Title, view.Tool.Description) {
			ordered = append(ordered, view)
		}
	}
	preview := make([]map[string]interface{}, 0, min(len(ordered), agentCapabilityPreviewLimit))
	for _, view := range ordered[:min(len(ordered), agentCapabilityPreviewLimit)] {
		reason := h.capabilityReason(view, "tools/8")
		preview = append(preview, map[string]interface{}{
			"name": view.Tool.Name, "kind": view.Kind, "description": agentDiscoverySummary(view.Tool.Description, 160),
			"side_effects": view.Tool.SideEffects, "confirm": view.Tool.Confirm,
			"available": view.Available, "callable": reason == "", "reason": agentDiscoverySummary(reason, 160),
		})
	}
	return preview
}
