// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"encoding/json"
	"net/url"
	"strings"
)

// Fallbacks apply only to the original vendor endpoint, never arbitrary
// compatible servers or lookalike/future model IDs. Native metadata wins.
// Sources checked 2026-09-30:
// https://developers.openai.com/api/docs/guides/latest-model
// https://developers.openai.com/api/docs/models/{model-id}
// https://platform.claude.com/docs/en/build-with-claude/effort
// https://ai.google.dev/gemini-api/docs/openai
// https://ai.google.dev/gemini-api/docs/thinking
func documentedModelEfforts(dialect, model string) []string {
	switch dialect {
	case "openai":
		switch model {
		case "gpt-6.1-sol", "gpt-6-astra":
			return []string{"low", "medium", "high", "xhigh", "max"}
		case "gpt-6-sol", "gpt-6-luna", "gpt-5.6", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna":
			return []string{"none", "low", "medium", "high", "xhigh", "max"}
		case "gpt-5.5", "gpt-5.5-2026-04-23", "gpt-5.4", "gpt-5.4-2026-03-05", "gpt-5.4-mini", "gpt-5.4-mini-2026-03-17", "gpt-5.4-nano", "gpt-5.4-nano-2026-03-17", "gpt-5.2", "gpt-5.2-2025-12-11":
			return []string{"none", "low", "medium", "high", "xhigh"}
		case "gpt-5.1", "gpt-5.1-2025-11-13":
			return []string{"none", "low", "medium", "high"}
		case "gpt-5", "gpt-5-2025-08-07", "gpt-5-mini", "gpt-5-mini-2025-08-07", "gpt-5-nano", "gpt-5-nano-2025-08-07":
			return []string{"minimal", "low", "medium", "high"}
		case "o1", "o1-2024-12-17", "o3", "o3-2025-04-16", "o3-mini", "o3-mini-2025-01-31", "o4-mini", "o4-mini-2025-04-16":
			return []string{"low", "medium", "high"}
		}
	case "anthropic":
		// A vendor's dated snapshot inherits its explicitly named family.
		if i := strings.LastIndexByte(model, '-'); i >= 0 && len(model[i+1:]) == 8 && decimalDigits(model[i+1:]) {
			model = model[:i]
		}
		switch model {
		case "claude-opus-4-5":
			return []string{"low", "medium", "high"}
		case "claude-opus-4-6", "claude-sonnet-4-6", "claude-mythos-preview":
			return []string{"low", "medium", "high", "max"}
		case "claude-opus-4-7", "claude-opus-4-8", "claude-opus-5", "claude-opus-5-5", "claude-sonnet-5", "claude-sonnet-5-5", "claude-fable-5", "claude-fable-5-1", "claude-mythos-5", "claude-mythos-5-1":
			return []string{"low", "medium", "high", "xhigh", "max"}
		}
	case "gemini":
		switch model {
		case "gemini-2.5-pro", "gemini-3.1-pro-preview", "gemini-3.1-flash-lite", "gemini-3-flash-preview", "gemini-3.6-flash", "gemini-3.5-flash-lite":
			// The OpenAI compatibility route maps minimal to low for Pro.
			return []string{"minimal", "low", "medium", "high"}
		case "gemini-2.5-flash", "gemini-2.5-flash-lite":
			return []string{"none", "minimal", "low", "medium", "high"}
		case "gemini-3.8-flash", "gemini-3.7-flash":
			return []string{"low", "medium", "high"}
		}
	}
	return nil
}

func decimalDigits(value string) bool {
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return value != ""
}

func isOfficialAnthropicEffortEndpoint(base string) bool {
	u, err := url.Parse(base)
	return err == nil && u.Scheme == "https" && u.Hostname() == "api.anthropic.com" && (u.Port() == "" || u.Port() == "443") && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && strings.TrimRight(u.EscapedPath(), "/") == ""
}

// Anthropic's Models API advertises per-level booleans, not one broad enum:
// https://platform.claude.com/docs/en/api/models
func anthropicModelEfforts(raw []byte) ([]string, bool) {
	var response struct {
		Capabilities struct {
			Effort map[string]json.RawMessage `json:"effort"`
		} `json:"capabilities"`
	}
	if json.Unmarshal(raw, &response) != nil || response.Capabilities.Effort == nil {
		return nil, false
	}
	var supported bool
	if json.Unmarshal(response.Capabilities.Effort["supported"], &supported) != nil {
		return nil, false
	}
	if !supported {
		return []string{}, true
	}
	levels := []string{}
	for _, level := range effortLevelsForDialect("anthropic") {
		var capability struct {
			Supported bool `json:"supported"`
		}
		if json.Unmarshal(response.Capabilities.Effort[level], &capability) == nil && capability.Supported {
			levels = append(levels, level)
		}
	}
	return levels, true
}
