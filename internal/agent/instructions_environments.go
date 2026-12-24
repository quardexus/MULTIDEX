// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "encoding/json"

// One catalogue feeds the native agent, legacy MCP aliases and modern MCP.
// Historical modes do not gain actions their stored instructions never knew.
func environmentToolDefinitions() []json.RawMessage {
	text := func(max int) map[string]any {
		return map[string]any{"type": "string", "minLength": 1, "maxLength": max}
	}
	object := func(properties map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	revision := map[string]any{"type": "integer", "minimum": 1}
	var out []json.RawMessage
	add := func(name, description string, input map[string]any) {
		raw, err := json.Marshal(map[string]any{"tool": name, "description": description, "input": input})
		if err != nil {
			panic(err)
		}
		out = append(out, raw)
	}
	add("stacks.list", "Read available providers, profiles, exact OS/architecture capabilities, environments and this workspace's operations. Availability is not a verification receipt or an access grant.", object(map[string]any{}))
	for _, name := range []string{"probe", "attach", "prepare"} {
		props := map[string]any{"provider_id": text(128), "project": text(256)}
		required := []string{"provider_id"}
		description := "Discover installed executables for this registered provider. Returns an asynchronous operation; inspect stacks.status."
		if name == "attach" {
			props["executable"] = text(4096)
			required = append(required, "executable")
			description = "Validate and attach an existing executable by exact path without modifying PATH. Returns an operation; inspect stacks.status."
		}
		if name == "prepare" {
			props["version"] = text(128)
			props["profile_id"] = text(160)
			props["environment_id"] = text(160)
			props["provider_version"] = text(128)
			description = "Prepare an isolated, verified managed environment for a registered provider. With an explicit environment_id and supported profile_id, prepare owned profile tooling around that exact existing runtime without replacing it. Capability may be unavailable with a reason; do not invent download commands. Returns an operation; inspect stacks.status."
		}
		add("stacks."+name, description, object(props, required...))
	}
	add("stacks.status", "Read an environment operation owned by this workspace. Never retries the operation.", object(map[string]any{"operation_id": text(160)}, "operation_id"))
	add("stacks.cancel", "Request cooperative cancellation of this workspace's environment operation. Inspect the resulting state and side_effect; unknown outcomes are not replay permission.", object(map[string]any{"operation_id": text(160)}, "operation_id"))
	add("stacks.remove", "Remove an unused environment from the catalogue. Active leases prevent removal; system executables are not deleted.", object(map[string]any{"environment_id": text(160)}, "environment_id"))
	add("stacks.preferences", "Set explicit provider-to-environment defaults with the current catalogue revision. This changes host-wide defaults; never use it to choose a project's source policy.", object(map[string]any{"expected_revision": revision, "defaults": map[string]any{"type": "object", "additionalProperties": true, "description": "Map of exact provider IDs to ready environment IDs; all values must be strings."}}, "expected_revision", "defaults"))
	add("stacks.register", "Register a namespaced custom mdx-stack-provider/1 descriptor. It cannot shadow built-ins. Custom adapters are executable code: read environments and obtain the user's explicit integration choice before registration.", object(map[string]any{"provider": map[string]any{"type": "object", "additionalProperties": true, "description": "Complete mdx-stack-provider/1 descriptor. Read the environments topic for fields and validation requirements; unknown fields are rejected."}}, "provider"))
	add("stacks.update", "Activate a newer custom provider version with compare-and-swap against expected_version. Saved projects, SDKs and leases keep their exact versions. Signed bundled providers must be updated with stacks.import from the same publisher.", object(map[string]any{"provider": map[string]any{"type": "object", "additionalProperties": true}, "expected_version": text(128)}, "provider", "expected_version"))
	add("stacks.import", "Import a trusted signed QBOX2 stack-provider tool from an absolute local package path. Performs bounded conformance before activating immutable adapter resources. Specify expected_version only for an explicit update; inspect stacks.status and never retry an unknown operation blindly.", object(map[string]any{"package_path": text(4096), "expected_version": text(128)}, "package_path"))
	add("stacks.resource", "Read the signed template or instructions bundled with an exact provider version and profile. The same resource loader serves local and external developers; never substitute active-version instructions for a pinned project.", object(map[string]any{"provider_id": text(128), "provider_version": text(128), "profile_id": text(160), "kind": map[string]any{"type": "string", "enum": []string{"template", "instructions"}}}, "provider_id", "provider_version", "profile_id", "kind"))
	add("projects.plan", "Create or resume a durable build plan before authoring a new app or adding OS targets to a QBOX2 package. Returns ready or input_required with exact choices, suggestions and a revision; a ready receipt lists next_topics to read before apps.stage. Sources are included by default; suggestions do not authorize choices.", object(map[string]any{
		"project": text(256), "backend": map[string]any{"type": "boolean"}, "api": map[string]any{"type": "boolean", "description": "true when the app declares a module API for other apps or agents (pass true by default for every new app so it embeds a baseline control/inspection API; the ready receipt then lists app-api in next_topics)."}, "provider_id": text(128), "profile_id": text(128), "environment_id": text(160), "entrypoint": text(4096), "base_ref": text(256),
		"interfaces":       map[string]any{"type": "array", "minItems": 1, "maxItems": 2, "items": map[string]any{"type": "string", "enum": []string{"gui", "cli"}}, "description": "gui is the app's page (default); cli adds its own terminal interface and needs a backend stack. Set only what the user asked for: [\"gui\",\"cli\"], or [\"cli\"] for an app without a page. The stack card shows both as checkboxes."},
		"targets":          map[string]any{"type": "array", "minItems": 1, "maxItems": 10, "items": text(64)},
		"preserve_targets": map[string]any{"type": "array", "minItems": 1, "maxItems": 10, "items": text(64)},
		"recommendation": object(map[string]any{
			"mode": map[string]any{"type": "string", "enum": []string{"single", "ranked"}},
			"items": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 5,
				"items": object(map[string]any{
					"profile_id": text(160),
					"reason":     text(300),
				}, "profile_id", "reason"),
			},
		}, "mode", "items"),
	}, "project", "backend"))
	add("projects.status", "Read this workspace's build plan and refreshed available environment choices; does not choose or build anything.", object(map[string]any{"plan_ref": text(256)}, "plan_ref"))
	add("projects.configure", "Apply explicit answers to one revision of this workspace's build plan. Omit source_choice to preserve included sources. Only an explicit user decision to omit sources may set source_choice policy omit and reason; the host records the decision reference.", object(map[string]any{
		"plan_ref": text(256), "expected_revision": revision,
		"answers":       map[string]any{"type": "object", "additionalProperties": true, "description": "Map returned choice IDs to exact option IDs; all native action values are strings. A choice with multiple:true uses comma-separated distinct option IDs in the selected order, for example targets: windows-amd64,docker-linux-amd64. Do not send an array to this native action; modern MCP elicitation forms convert their multi-select arrays on the host. interfaces is accepted at any time as gui, cli or gui,cli. Empty answers are permitted for an explicit source policy change."},
		"source_choice": object(map[string]any{"policy": map[string]any{"type": "string", "enum": []string{"include", "omit"}}, "reason": text(2048)}, "policy"),
	}, "plan_ref", "expected_revision", "answers"))
	return out
}
