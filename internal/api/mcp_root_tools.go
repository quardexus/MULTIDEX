// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"encoding/json"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appcontract"
)

var mcpNativeDevelopmentNames = []string{
	"stacks.list", "stacks.probe", "stacks.attach", "stacks.prepare", "stacks.status", "stacks.cancel", "stacks.remove", "stacks.preferences", "stacks.register", "stacks.update", "stacks.import", "stacks.resource", "projects.plan", "projects.configure", "projects.status",
	"apps.list", "apps.describe", "apps.call", "sources.versions", "sources.open",
	"sources.list", "sources.read", "sources.search", "apps.stage", "apps.dependencies", "apps.build", "apps.build_status", "apps.install", "ui.windows", "ui.call", "host.call", "main_agent.call",
}

func mcpNativeDevelopmentName(alias string) (string, bool) {
	for _, name := range mcpNativeDevelopmentNames {
		if strings.ReplaceAll(name, ".", "__") == alias {
			return name, true
		}
	}
	return "", false
}

func mcpReservedToolName(alias string) bool {
	if alias == "instructions__read" || mcpWorkflowTool(alias) {
		return true
	}
	_, ok := mcpNativeDevelopmentName(alias)
	return ok
}

func mcpWorkflowTool(alias string) bool {
	switch alias {
	case "development__status", "development__wait", "development__cancel", "development__list", "development__call", "development__workspace":
		return true
	}
	return false
}

func mcpRootTools() []map[string]interface{} {
	out := []map[string]interface{}{mcpDevelopmentInstructionTool(), {
		"name": "development__status", "title": "Read a saved MCP request",
		"description": "Read the original request and exact saved receipt in this workspace. Does not execute or retry anything. Use after pending, disconnect or unknown outcome.",
		"inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"request_id": map[string]interface{}{"type": "string", "minLength": 1, "maxLength": 256}}, "required": []string{"request_id"}, "additionalProperties": false},
		"annotations": map[string]interface{}{"readOnlyHint": true, "idempotentHint": true, "openWorldHint": false},
	}}
	actions := make([]interface{}, len(mcpNativeDevelopmentNames))
	for i, name := range mcpNativeDevelopmentNames {
		actions[i] = name
	}
	out = append(out, map[string]interface{}{
		"name": "development__call", "title": "Call an authorized Multidex action",
		"description": "Preferred for ordinary MCP clients: call an enabled native module, host or main-agent action with its exact arguments and stable request_id, without custom transport metadata. Read native schemas from the corresponding advertised aliases. For module APIs use tool apps.call and arguments {app,tool,args}. Read development__status after pending/disconnect. A supplied plan_id is an existing trusted UI approval, not self-approval. Backend apps run behind /v1/<app-name>/ (prefix stripped): read build/server and keep frontend fetch/asset URLs module-relative (fetch('api/...'), src=\"app.js\"), never leading /.",
		"inputSchema": map[string]interface{}{"type": "object", "additionalProperties": false, "required": []string{"tool", "arguments", "request_id"}, "properties": map[string]interface{}{
			"tool":       map[string]interface{}{"type": "string", "enum": actions},
			"arguments":  map[string]interface{}{"type": "object", "description": "Exact native action arguments, validated against the same contract as the built-in agent."},
			"request_id": map[string]interface{}{"type": "string", "minLength": 1, "maxLength": 256},
			"plan_id":    map[string]interface{}{"type": "string", "minLength": 1, "maxLength": 256},
		}},
		"annotations": map[string]interface{}{"readOnlyHint": false, "idempotentHint": true, "openWorldHint": true},
	}, map[string]interface{}{
		"name": "development__workspace", "title": "Inspect or resume a private development workspace",
		"description": "With no arguments, obtain the current private resume_credential. Keep it in private client/task state, never in shared source, reports or messages. After a new connection, pass that credential here before accessing earlier refs/requests. Resuming affects future calls only; it neither cancels nor reassigns accepted operations. No custom initialize metadata is required.",
		"inputSchema": map[string]interface{}{"type": "object", "additionalProperties": false, "properties": map[string]interface{}{"resume_credential": map[string]interface{}{"type": "string", "minLength": 43, "maxLength": 43}}},
		"annotations": map[string]interface{}{"readOnlyHint": false, "idempotentHint": true, "openWorldHint": false},
	})
	out = append(out, mcpOperationTools()...)
	for _, tool := range out {
		if name := tool["name"].(string); mcpWorkflowTool(name) && name != "development__workspace" {
			properties := tool["inputSchema"].(map[string]interface{})["properties"].(map[string]interface{})
			properties["workspace_credential"] = map[string]interface{}{"type": "string", "minLength": 43, "maxLength": 43, "description": "Private workspace resume credential. Required on each modern request unless params._meta mdx/workspace_id supplies it; never put it in project files or reports."}
		}
	}
	for _, name := range mcpNativeDevelopmentNames {
		raw, ok := agent.ToolContractForMode(name, "tools/8")
		if !ok {
			raw, ok = mcpHostContract(name)
		}
		if !ok {
			panic("missing shared MCP development contract: " + name)
		}
		var descriptor struct {
			Description string                 `json:"description"`
			Input       map[string]interface{} `json:"input"`
		}
		if json.Unmarshal(raw, &descriptor) != nil {
			panic("invalid shared development contract")
		}
		read := name == "apps.list" || name == "apps.describe" || name == "apps.build_status" || name == "sources.versions" || name == "sources.list" || name == "sources.read" || name == "sources.search" || name == "ui.windows" || name == "stacks.list" || name == "stacks.status" || name == "projects.status"
		description := descriptor.Description
		if !read {
			description += " Supply a stable params._meta mdx/dedup_key; preserve request_id and use development__status if pending. Do not repeat unknown effects."
		}
		out = append(out, map[string]interface{}{
			"name": strings.ReplaceAll(name, ".", "__"), "title": name, "description": description, "inputSchema": descriptor.Input,
			"_meta":       map[string]interface{}{"mdx/native_action": name, "mdx/mode": "tools/8"},
			"annotations": map[string]interface{}{"readOnlyHint": read, "idempotentHint": true, "openWorldHint": false},
		})
	}
	return out
}

func mcpSpecialArgs(name string, args map[string]interface{}) (map[string]interface{}, error) {
	if topic, _ := args["topic"].(string); name == "instructions__read" && len(args) == 1 && agent.UnlistedInstructionTopic(topic) {
		return args, nil
	}
	for _, tool := range mcpRootTools() {
		if tool["name"] != name {
			continue
		}
		// Validate the same JSON representation clients receive. Locally
		// authored []string/int schema values must not bypass a validator that
		// expects decoded JSON arrays/numbers for required and length bounds.
		raw, err := json.Marshal(tool["inputSchema"])
		if err != nil {
			return nil, err
		}
		var schema map[string]interface{}
		if err := json.Unmarshal(raw, &schema); err != nil {
			return nil, err
		}
		normalized, err := appcontract.ApplyDefaultsAndValidate(schema, args)
		if err != nil {
			return nil, err
		}
		return normalized.(map[string]interface{}), nil
	}
	return args, nil
}

// A receipt envelope is stable for synchronous reads, pending work and saved
// results. Module output schemas describe receipt.result, not the envelope.
func mcpReceiptResult(receipt agent.ToolReceipt) map[string]interface{} {
	raw, _ := json.Marshal(receipt)
	var structured map[string]interface{}
	_ = json.Unmarshal(raw, &structured)
	return map[string]interface{}{"content": []map[string]interface{}{{"type": "text", "text": string(raw)}}, "structuredContent": structured, "isError": !receipt.OK}
}

func mcpReceiptOutputSchema() map[string]interface{} {
	return map[string]interface{}{"type": "object", "required": []string{"ok"}, "additionalProperties": false, "properties": map[string]interface{}{
		"ok": map[string]interface{}{"type": "boolean"}, "result": map[string]interface{}{},
		"call_id": map[string]interface{}{"type": "string"}, "elapsed_ms": map[string]interface{}{"type": "integer"},
		"idem_hit": map[string]interface{}{"type": "boolean"}, "may_have_executed": map[string]interface{}{"type": "boolean"},
		"error": map[string]interface{}{"type": "object", "required": []string{"code", "message"}, "additionalProperties": false, "properties": map[string]interface{}{
			"code": map[string]interface{}{"type": "string"}, "message": map[string]interface{}{"type": "string"}, "schema_path": map[string]interface{}{"type": "string"}, "hint": map[string]interface{}{"type": "string"}, "retryable": map[string]interface{}{"type": "boolean"}, "truncated": map[string]interface{}{"type": "boolean"},
		}},
	}}
}
