// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/inference"
)

type mcpHostAction struct {
	permission string
	read       bool
	schema     map[string]interface{}
}

func mcpHostObject(properties map[string]interface{}, required ...string) map[string]interface{} {
	return map[string]interface{}{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}
func mcpHostString(max int) map[string]interface{} {
	return map[string]interface{}{"type": "string", "minLength": 1, "maxLength": max}
}
func mcpHostInteger(fallback, minimum, maximum int) map[string]interface{} {
	return map[string]interface{}{"type": "integer", "default": fallback, "minimum": minimum, "maximum": maximum}
}
func mcpHostActions(name string) map[string]mcpHostAction {
	empty := mcpHostObject(map[string]interface{}{})
	if name == "host.call" {
		return map[string]mcpHostAction{
			"settings.get": {"host_control", true, empty},
			"settings.update": {"host_control", false, mcpHostObject(map[string]interface{}{
				"only_localhost": map[string]interface{}{"type": "boolean", "enum": []interface{}{true}, "description": "true closes the local network; only the user can open it, in Settings"}, "open_browser": map[string]interface{}{"type": "boolean"},
				"close_to_tray": map[string]interface{}{"type": "boolean"}, "autostart_modules": map[string]interface{}{"type": "boolean"},
			})},
			"modules.start":     {"host_control", false, mcpHostObject(map[string]interface{}{"app": mcpHostString(128)}, "app")},
			"modules.stop":      {"host_control", false, mcpHostObject(map[string]interface{}{"app": mcpHostString(128)}, "app")},
			"modules.autostart": {"host_control", false, mcpHostObject(map[string]interface{}{"app": mcpHostString(128), "enabled": map[string]interface{}{"type": "boolean"}}, "app", "enabled")},
			"modules.console":   {"host_control", true, mcpHostObject(map[string]interface{}{"app": mcpHostString(128)}, "app")},
			"update.status":     {"maintenance", true, empty},
			"update.start":      {"maintenance", false, mcpHostObject(map[string]interface{}{"manifest": map[string]interface{}{"type": "object"}}, "manifest")},
			"update.cancel":     {"maintenance", false, empty},
			"shutdown":          {"maintenance", false, empty},
		}
	}
	if name == "main_agent.call" {
		return map[string]mcpHostAction{
			"list":    {"main_agent", true, mcpHostObject(map[string]interface{}{"limit": mcpHostInteger(50, 1, 100), "cursor": mcpHostString(2048)})},
			"get":     {"main_agent", true, mcpHostObject(map[string]interface{}{"session_id": mcpHostString(128), "limit": mcpHostInteger(1, 1, 20), "before": mcpHostInteger(0, 0, 1<<30)}, "session_id")},
			"send":    {"main_agent", false, mcpHostObject(map[string]interface{}{"session_id": mcpHostString(128), "text": mcpHostString(131072), "provider": mcpHostString(256), "model": mcpHostString(256), "effort": mcpHostString(32)}, "session_id", "text")},
			"request": {"main_agent", true, mcpHostObject(map[string]interface{}{"session_id": mcpHostString(128), "request_id": mcpHostString(128)}, "session_id", "request_id")},
			"text":    {"main_agent", true, mcpHostObject(map[string]interface{}{"session_id": mcpHostString(128), "turn_id": mcpHostString(128), "field": map[string]interface{}{"type": "string", "enum": []string{"output", "draft", "text"}, "default": "output"}, "offset": mcpHostInteger(0, 0, 1<<30), "limit": mcpHostInteger(8192, 1, 65536)}, "session_id", "turn_id")},
			"stop":    {"main_agent", false, mcpHostObject(map[string]interface{}{"session_id": mcpHostString(128), "turn_id": mcpHostString(128)}, "session_id", "turn_id")},
			"catalog": {"main_agent", true, empty},
			"models":  {"main_agent", true, mcpHostObject(map[string]interface{}{"provider": mcpHostString(256), "model": mcpHostString(256)}, "provider")},
		}
	}
	return nil
}

func mcpHostPermission(name string, args map[string]interface{}) string {
	if name == "main_agent.call" {
		return "main_agent"
	}
	action, _ := args["action"].(string)
	return mcpHostActions(name)[action].permission
}
func mcpHostNeedsJournal(name string, args map[string]interface{}) bool {
	action, _ := args["action"].(string)
	definition, ok := mcpHostActions(name)[action]
	return ok && !definition.read
}
func mcpHostContract(name string) (json.RawMessage, bool) {
	actions := mcpHostActions(name)
	if len(actions) == 0 {
		return nil, false
	}
	names := make([]string, 0, len(actions))
	schemas := map[string]interface{}{}
	for action, definition := range actions {
		names = append(names, action)
		schemas[action] = definition.schema
	}
	sort.Strings(names)
	description := "Call the existing native Multidex API under the corresponding MCP permission. Use development__call with a stable request_id, tool=" + name + " and arguments={action,arguments}. Each action has its exact arguments schema in action_schemas. Accepted work is not completed work; inspect the saved receipt. MCP permissions, diagnostic ports and bus grants cannot be changed by these tools."
	if name == "main_agent.call" {
		description = "Communicate with the main agent under the separate main_agent permission. Delegated tasks run with the main agent's ordinary authority, independently of direct MCP permission groups; explicit API confirm:true still requires trusted UI approval. Use an observed main session_id. send inherits its provider/model unless supplied, preserves an active turn by returning busy, and does not focus the desktop. Use development__call with a stable request_id. Read the returned native request_id with action request; read long answers with text. action_schemas contains exact per-action arguments."
	}
	input := mcpHostObject(map[string]interface{}{"action": map[string]interface{}{"type": "string", "enum": names}, "arguments": map[string]interface{}{"type": "object"}}, "action", "arguments")
	// The schema extension is data for clients; validation below applies the
	// selected schema, rather than trusting a descriptive list of arguments.
	input["action_schemas"] = schemas
	raw, _ := json.Marshal(map[string]interface{}{"description": description, "input": input})
	return raw, true
}

func (s *Server) executeMCPHostOperation(ctx context.Context, scope agent.CallScope, name string, args map[string]interface{}, commit func(agent.ToolIntent) error) (agent.ToolReceipt, bool) {
	return s.executeHostOperation(ctx, scope, name, args, commit, s.requireMCPPermission)
}

// executeHostOperation runs one native operation if the caller's own
// permission rule lets it.
func (s *Server) executeHostOperation(ctx context.Context, scope agent.CallScope, name string, args map[string]interface{}, commit func(agent.ToolIntent) error, permit func(string) *agent.ToolError) (agent.ToolReceipt, bool) {
	actions := mcpHostActions(name)
	if actions == nil {
		return agent.ToolReceipt{}, false
	}
	action, _ := args["action"].(string)
	definition, ok := actions[action]
	if !ok {
		return agentToolFailure("invalid_args", "Unknown native action"), true
	}
	if denied := permit(definition.permission); denied != nil {
		return agent.ToolReceipt{Error: denied}, true
	}
	raw, _ := json.Marshal(definition.schema)
	var schema map[string]interface{}
	_ = json.Unmarshal(raw, &schema)
	value, err := appcontract.ApplyDefaultsAndValidate(schema, args["arguments"])
	if err != nil {
		return agentToolFailure("invalid_args", err.Error()), true
	}
	parameters, ok := value.(map[string]interface{})
	if !ok {
		return agentToolFailure("invalid_args", "Action arguments must be an object"), true
	}
	if app, exists := parameters["app"].(string); exists && (!agentLocalAppName(app) || !moduleNameRe.MatchString(app)) {
		return agentToolFailure("invalid_args", "Use an exact installed module alias"), true
	}
	if name == "main_agent.call" && action != "catalog" && action != "models" {
		if s.conversations == nil {
			return agentToolFailure("host_unavailable", "The main agent service is unavailable"), true
		}
		if id, exists := parameters["session_id"].(string); exists && !s.conversations.IsMainAgentSession(id) {
			return agentToolFailure("invalid_target", "The observed session must belong to the main agent"), true
		}
	}
	contract, _ := mcpHostContract(name)
	intentData := map[string]interface{}{"action": action, "arguments": parameters}
	if name == "main_agent.call" && action == "send" {
		intentData["recovery"] = map[string]string{"session_id": parameters["session_id"].(string), "native_request_id": mcpMainAgentRequestID(scope)}
	}
	intentArgs, _ := json.Marshal(intentData)
	if err := commit(agent.ToolIntent{CallID: scope.StepID, Capability: name + ":" + action, Args: intentArgs, Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error()), true
	}
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", err.Error()), true
	}
	if denied := permit(definition.permission); denied != nil {
		return agent.ToolReceipt{Error: denied}, true
	}
	if name == "main_agent.call" {
		return s.mcpMainAgentOperation(ctx, scope, action, parameters), true
	}
	return s.mcpNativeHostOperation(ctx, action, parameters), true
}

// This adapter uses a fixed handler allowlist, not a URL supplied by the model.
// Native validation, module lifecycle locks and update signature checks remain
// the only implementation of their operations.
func (s *Server) mcpNativeHostOperation(ctx context.Context, action string, args map[string]interface{}) agent.ToolReceipt {
	method := http.MethodPost
	var handler http.HandlerFunc
	body := interface{}(map[string]interface{}{})
	values := map[string]string{}
	switch action {
	case "settings.get":
		method, handler = http.MethodGet, s.handleGetSettings
	case "settings.update":
		method, handler, body = http.MethodPut, s.handlePutSettings, args
	case "modules.start":
		handler = s.handleStartModule
		values["name"] = args["app"].(string)
	case "modules.stop":
		handler = s.handleStopModule
		values["name"] = args["app"].(string)
	case "modules.autostart":
		method, handler = http.MethodPut, s.handleModuleAutostart
		values["name"] = args["app"].(string)
		body = map[string]interface{}{"autostart": args["enabled"]}
	case "modules.console":
		method, handler = http.MethodGet, s.handleModuleConsoleCapability
		values["name"] = args["app"].(string)
	case "update.status":
		method, handler = http.MethodGet, s.handleSelfUpdateStatus
	case "update.start":
		handler = s.handleSelfUpdateStart
		body = args["manifest"]
	case "update.cancel":
		handler = s.handleSelfUpdateCancel
	case "shutdown":
		handler = s.handleDebugShutdown
	default:
		return agentToolFailure("invalid_args", "Unknown native action")
	}
	return mcpNativeHandler(ctx, method, handler, body, values, nil)
}

func mcpMainAgentRequestID(scope agent.CallScope) string {
	hash := sha256.Sum256([]byte(scope.SessionID + "\x00" + scope.StepID))
	return "mcp-" + hex.EncodeToString(hash[:])
}

func mcpMainAgentRoute(snapshot agent.Snapshot) (provider, model, effort string) {
	// Match the native composer's next-message preference: a newer saved
	// choice overrides history; an older choice does not override a later turn.
	var latest *agent.Turn
	if len(snapshot.Turns) != 0 {
		latest = &snapshot.Turns[len(snapshot.Turns)-1]
	}
	choice := snapshot.ComposerRoute
	if choice != nil && choice.Provider != "" && (latest == nil || !choice.UpdatedAt.Before(latest.AcceptedAt)) {
		return choice.Provider, choice.Model, choice.Effort
	}
	if latest != nil && latest.Provider != "" {
		return latest.Provider, latest.Model, latest.Effort
	}
	if snapshot.Provider != "" {
		return snapshot.Provider, snapshot.Model, snapshot.Effort
	}
	if snapshot.Instance != nil && snapshot.Instance.Provider != "" {
		return snapshot.Instance.Provider, snapshot.Instance.Model, snapshot.Instance.Effort
	}
	if choice != nil {
		return choice.Provider, choice.Model, choice.Effort
	}
	return "", "", ""
}

func (s *Server) mcpMainAgentOperation(ctx context.Context, scope agent.CallScope, action string, args map[string]interface{}) agent.ToolReceipt {
	id, _ := args["session_id"].(string)
	values := map[string]string{"id": id}
	query := url.Values{}
	for _, key := range []string{"limit", "cursor", "before", "offset", "field", "model"} {
		if value, ok := args[key]; ok {
			query.Set(key, fmt.Sprint(value))
		}
	}
	var handler http.HandlerFunc
	switch action {
	case "list":
		handler = s.handleConversationList
	case "get":
		handler = s.handleConversationGet
	case "request":
		handler = s.handleConversationRequest
		values["request"] = args["request_id"].(string)
	case "text":
		handler = s.handleConversationText
		values["turn"] = args["turn_id"].(string)
	case "stop":
		handler = s.handleConversationStop
		values["turn"] = args["turn_id"].(string)
	case "send":
		snapshot, err := s.conversations.Get(id, 0, 1)
		if err != nil {
			return agentToolFailure("invalid_target", err.Error())
		}
		provider, _ := args["provider"].(string)
		model, _ := args["model"].(string)
		effort, _ := args["effort"].(string)
		if provider == "" {
			if snapshot.ComposerRouteError != "" {
				return agentToolFailure("route_unavailable", "The saved next-message route could not be read; inspect the session or supply an explicit provider")
			}
			var inheritedModel, inheritedEffort string
			provider, inheritedModel, inheritedEffort = mcpMainAgentRoute(snapshot)
			if model == "" {
				model = inheritedModel
			}
			if effort == "" {
				effort = inheritedEffort
			}
		}
		if !validCatalogProvider(provider) {
			return agentToolFailure("invalid_args", "Choose a provider from main_agent.call catalog or use a session with an existing provider")
		}
		requestID := mcpMainAgentRequestID(scope)
		body := map[string]interface{}{"request_id": requestID, "text": args["text"], "provider": provider, "model": model, "effort": effort, "present": false}
		receipt := mcpNativeHandler(ctx, http.MethodPost, s.handleConversationSend, body, values, nil)
		// The native admission service rejects these before accepting a new
		// turn. Other handler failures may follow a partial effect.
		if receipt.Error != nil && receipt.Error.Code == "native_rejected" {
			var rejected struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(receipt.Result, &rejected) == nil && (rejected.Code == "busy" || rejected.Code == "conflict") {
				receipt.MayHaveExecuted = false
			}
		}
		return receipt
	case "catalog", "models":
		if s.providers == nil {
			return agentToolFailure("host_unavailable", "Provider catalog unavailable")
		}
		source := agentCatalogSource{providers: func() []inference.ProviderConfig { return s.providers.Store().Load().Providers }, cli: inference.CLIAgentsSnapshot, local: inference.ProbeLocalServers, builtin: inference.BuiltinCombinedStatus, models: s.providers.DescribeModels}
		routes := s.agentCatalogRoutes(source)
		if action == "catalog" {
			handler = routes["GET "+agentCatalogPath]
		} else {
			provider := args["provider"].(string)
			if !validCatalogProvider(provider) {
				return agentToolFailure("invalid_args", "Invalid provider route")
			}
			handler = routes["GET "+agentCatalogPath+"/{provider}/models"]
			values["provider"] = provider
		}
	default:
		return agentToolFailure("invalid_args", "Unknown main agent action")
	}
	method := http.MethodGet
	if action == "stop" {
		method = http.MethodPost
	}
	return mcpNativeHandler(ctx, method, handler, map[string]interface{}{}, values, query)
}

type mcpNativeResponse struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	overflow bool
}

func (w *mcpNativeResponse) Header() http.Header { return w.header }
func (w *mcpNativeResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *mcpNativeResponse) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.body.Len()+len(data) > 2<<20 {
		w.overflow = true
		return len(data), nil
	}
	return w.body.Write(data)
}
func (w *mcpNativeResponse) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
}
func mcpNativeHandler(ctx context.Context, method string, handler http.HandlerFunc, body interface{}, values map[string]string, query url.Values) agent.ToolReceipt {
	if handler == nil {
		return agentToolFailure("host_unavailable", "Native operation unavailable")
	}
	raw, _ := json.Marshal(body)
	r, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1/mcp-native-operation", bytes.NewReader(raw))
	if err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("User-Agent", "Multidex-MCP-Native/1")
	r.Header.Set("Content-Type", "application/json")
	r.URL.RawQuery = query.Encode()
	for key, value := range values {
		r.SetPathValue(key, value)
	}
	w := &mcpNativeResponse{header: make(http.Header)}
	handler(w, r)
	if w.overflow {
		receipt := agentToolFailure("result_too_large", "Native result exceeds 2 MiB; use a smaller page or bounded text reads")
		receipt.MayHaveExecuted = method != http.MethodGet
		return receipt
	}
	var result interface{}
	if err := json.Unmarshal(w.body.Bytes(), &result); err != nil {
		receipt := agentToolFailure("native_response_invalid", "Native handler did not return JSON")
		receipt.MayHaveExecuted = method != http.MethodGet
		return receipt
	}
	if w.status < 200 || w.status >= 300 {
		message := "Native operation rejected"
		if object, ok := result.(map[string]interface{}); ok {
			for _, key := range []string{"error", "detail"} {
				if value, ok := object[key].(string); ok && strings.TrimSpace(value) != "" {
					message = value
					break
				}
			}
		}
		receipt := agentToolFailure("native_rejected", message)
		receipt.Result = json.RawMessage(w.body.Bytes())
		// Native lifecycle handlers can report a 4xx after a partial effect.
		// HTTP status alone is not evidence that a write did not execute.
		receipt.MayHaveExecuted = method != http.MethodGet
		return receipt
	}
	return agent.ToolReceipt{OK: true, Result: json.RawMessage(w.body.Bytes())}
}
