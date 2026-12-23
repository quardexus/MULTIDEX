// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// providers.go is the platform provider layer. Discovery: the "providers"
// virtual app answers typed providers.list / providers.describe over the app
// bus with the same sanitization as GET /api/v1/agent/providers — api_key and
// extra-header values are not representable in the response types, so a
// serialization of them can never carry a secret. Data plane: a reverse proxy
// under /api/v1/providers/{id}/... that resolves the configured provider, strips
// the caller's own credential headers, injects the platform-held credential
// per the provider type's convention and forwards status, headers and body
// unbuffered. Cancellation follows the hold-connection contract: only the
// caller's request context and the provider's explicitly configured
// timeout_seconds end an exchange — no overall client timeout, no
// response-header timeout, no watchdog.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/inference"
)

// The same defaults the shared inference client applies (see internal/inference
// anthropic.go); duplicated literals because those constants are deliberately
// package-private.
const (
	providersAnthropicBaseURL   = "https://api.anthropic.com"
	providersAnthropicVersion   = "2023-06-01"
	providerAppMaxBodyBytes     = 256 << 10
	providerAppMaxOutputTokens  = 4096
	providerAppRPM              = 12
	providerAppConcurrency      = 2
	providerAppHourlyUnits      = 100_000
	providerAppDailyUnits       = 300_000
	providerAppMaxResponseBytes = 8 << 20
)

type providerAppQuota struct {
	minuteStart time.Time
	hourStart   time.Time
	dayStart    time.Time
	requests    int
	active      int
	hourUnits   int64
	dayUnits    int64
}

type providerQuotaDenial struct {
	Reason         string
	ResetSeconds   int
	RemainingUnits int64
}

var errProviderResponseTooLarge = errors.New("provider response exceeds the app byte limit")

// providerSummary is the sanitized, typed discovery view of one configured
// provider. Header names are exposed — a caller needs to know an Azure
// api-key or an OpenRouter attribution header is already covered — but their
// values, like the API key itself, have no field to live in.
type providerSummary struct {
	ID             string   `json:"id"`
	Type           string   `json:"type"`
	Name           string   `json:"name"`
	BaseURL        string   `json:"base_url"`
	Model          string   `json:"model"`
	MaxTokens      int      `json:"max_tokens"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	HasKey         bool     `json:"has_key"`
	HeaderKeys     []string `json:"header_keys"`
	ProxyBase      string   `json:"proxy_base"`
}

type providersListResult struct {
	Providers []providerSummary    `json:"providers"`
	Current   *agent.ComposerRoute `json:"current,omitempty"`
}

type providersDescribeResult struct {
	Provider providerSummary `json:"provider"`
}

// providersDeclaration is the signed platform contract for the "providers"
// virtual app.
func providersDeclaration() *appcontract.Declaration {
	return &appcontract.Declaration{
		Version: "1.0", Transport: "http", HTTPBase: "platform/providers",
		Tools: []appcontract.Tool{
			{
				Name: "current", Title: "Current agent connection",
				Description: "Returns the main agent picker's exact provider, model and effort together. Supports API, local, built-in and ready-made agent routes. Use these fields with your own agent instance; no main chat messages, session IDs or credentials are shared. Read again when a new task should follow the user's latest selection.",
				Input:       map[string]interface{}{"type": "object", "additionalProperties": false},
				Output:      map[string]interface{}{"type": "object"},
				SideEffects: "read", TimeoutMS: 10000, Transport: "http",
			},
			{
				Name: "list", Title: "List AI providers",
				Description: "Lists configured AI providers with sanitized connection metadata and local proxy paths. The optional current field contains the main agent picker's provider, model and effort, including ready-made agents. Never returns keys or header values.",
				Input:       map[string]interface{}{"type": "object", "additionalProperties": false},
				Output:      map[string]interface{}{"type": "object"},
				SideEffects: "read", TimeoutMS: 10000, Transport: "http",
			},
			{
				Name: "describe", Title: "Describe an AI provider",
				Description: "Returns the sanitized connection metadata of one configured AI provider addressed by its id.",
				Input: map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"provider": map[string]interface{}{"type": "string"},
					},
					"required":             []interface{}{"provider"},
					"additionalProperties": false,
				},
				Output:      map[string]interface{}{"type": "object"},
				SideEffects: "read", TimeoutMS: 10000, Transport: "http",
			},
			{
				Name: "agent", Title: "Run a configured AI agent",
				Description: "Runs one isolated AI-agent turn with a module-owned instruction through a configured Multidex provider. Provider credentials and private reasoning are never returned.",
				Input: map[string]interface{}{
					"type": "object", "properties": map[string]interface{}{
						"provider":        map[string]interface{}{"type": "string"},
						"model":           map[string]interface{}{"type": "string"},
						"instruction":     map[string]interface{}{"type": "string", "maxLength": 32768},
						"input":           map[string]interface{}{"type": "string", "maxLength": 262144},
						"timeout_seconds": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 3600},
					}, "required": []interface{}{"provider", "instruction", "input"}, "additionalProperties": false,
				},
				Output: map[string]interface{}{"type": "object"}, SideEffects: "write",
				RequireGrant: true, TimeoutMS: 0, Transport: "http",
			},
			{
				Name: "infer", Title: "Run provider inference",
				Description: "Sends one generation request through a configured AI provider using the platform-held credential. This can transmit prompt data and consume paid provider quota.",
				Input: map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"provider":  map[string]interface{}{"type": "string"},
						"operation": map[string]interface{}{"type": "string"},
					},
					"required":             []interface{}{"provider", "operation"},
					"additionalProperties": false,
				},
				Output:       map[string]interface{}{"type": "object"},
				SideEffects:  "write",
				RequireGrant: true,
				TimeoutMS:    0,
				Transport:    "http",
			},
		},
	}
}

// callVirtualApp routes bus calls addressed to platform virtual apps:
// provider discovery takes "providers", the scheduler "cron" and host UI
// discovery "mdx".
func (s *Server) callVirtualApp(ctx context.Context, principal, target, tool string, args map[string]interface{}) appbus.CallResponse {
	switch target {
	case "mdx":
		return s.callMDXTool(tool)
	case "providers":
		return s.callProviderTool(ctx, principal, target, tool, args)
	case "cron":
		return s.callCronTool(ctx, principal, tool, args)
	case "plexus":
		return s.callPlexusTool(ctx, principal, tool, args)
	}
	return appbus.CallResponse{Error: &appbus.CallError{
		Code: "unknown_target", Message: "unknown platform application", Hint: "Choose an application listed by apps.list.",
	}}
}

func (s *Server) callProviderTool(ctx context.Context, principal string, target, tool string, args map[string]interface{}) appbus.CallResponse {
	if target != "providers" || s.providers == nil {
		return providerToolFailure("unknown_target", "provider discovery is unavailable")
	}
	switch tool {
	case "current":
		route, err := s.currentProviderRoute()
		if err != nil {
			return providerToolFailure("current_unavailable", err.Error())
		}
		if route.Provider == "" {
			return providerToolFailure("current_unavailable", "select a provider in the main agent first")
		}
		return appbus.CallResponse{OK: true, Result: route}
	case "list":
		settings := s.providers.Store().Load()
		result := providersListResult{Providers: make([]providerSummary, 0, len(settings.Providers))}
		for _, cfg := range settings.Providers {
			result.Providers = append(result.Providers, summarizeProviderForContext(ctx, cfg))
		}
		if route, err := s.currentProviderRoute(); err == nil && route.Provider != "" {
			result.Current = &route
		}
		return appbus.CallResponse{OK: true, Result: result}
	case "describe":
		id, _ := args["provider"].(string)
		cfg, ok := s.providers.Store().Get(strings.TrimSpace(id))
		if !ok {
			return providerToolFailure("unknown_target", "provider is not configured")
		}
		return appbus.CallResponse{OK: true, Result: providersDescribeResult{Provider: summarizeProviderForContext(ctx, cfg)}}
	case "agent":
		provider, _ := args["provider"].(string)
		model, _ := args["model"].(string)
		instruction, _ := args["instruction"].(string)
		input, _ := args["input"].(string)
		timeoutSet := false
		var timeout float64
		switch value := args["timeout_seconds"].(type) {
		case float64:
			timeout = value
			timeoutSet = true
		case json.Number:
			// The bus validates integers through a UseNumber JSON round trip.
			var convErr error
			timeout, convErr = value.Float64()
			if convErr != nil {
				return providerToolFailure("invalid_arguments", "timeout_seconds must be a finite number")
			}
			timeoutSet = true
		}
		if timeoutSet && (math.IsNaN(timeout) || math.IsInf(timeout, 0) || timeout < 0) {
			return providerToolFailure("invalid_arguments", "timeout_seconds must be a non-negative finite number")
		}
		cfg, ok := s.providers.Store().Get(strings.TrimSpace(provider))
		if !ok {
			return providerToolFailure("unknown_target", "provider is not configured")
		}
		model = strings.TrimSpace(model)
		if strings.HasPrefix(principal, "app:") && s.appBus != nil {
			owner := strings.TrimPrefix(principal, "app:")
			if !s.appBus.Grants().Allowed(s.appBus.GrantPrincipal(owner), providerGrantTarget(cfg), "infer") {
				s.publishProviderGrantRequired(owner, cfg)
				return providerToolFailure("not_granted", "this provider/model requires an explicit provider-specific grant")
			}
			// The same limits as the provider data plane: configured model, output cap, quota.
			configured := strings.TrimSpace(cfg.Model)
			if configured == "" {
				return providerToolFailure("invalid_arguments", "apps may use only providers with a configured model")
			}
			if model != "" && model != configured {
				return providerToolFailure("invalid_arguments", "model must exactly match the provider's configured model")
			}
			model = configured
			limit := providerOutputLimit(cfg)
			release, denial, allowed := s.acquireProviderAppQuota(s.appBus.GrantPrincipal(owner), cfg.ID, int64(len(instruction)+len(input)+limit))
			if !allowed {
				return providerToolFailure("quota_exceeded", fmt.Sprintf("%s; retry in %d s", denial.Reason, denial.ResetSeconds))
			}
			defer release()
			ctx = inference.WithOutputLimit(ctx, limit)
		}
		// Only an explicit timeout_seconds bounds the model call.
		if timeout > 3600 {
			timeout = 3600
		}
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(timeout*float64(time.Second)))
			defer cancel()
		}
		result, err := s.providers.Complete(ctx, inference.Request{Provider: "api:" + cfg.ID, Model: model, System: instruction, Messages: []inference.Message{{Role: "user", Content: input}}})
		if err != nil {
			return providerToolFailure("provider_error", err.Error())
		}
		return appbus.CallResponse{OK: true, Result: map[string]interface{}{
			"text": result.Text, "finish_reason": result.FinishReason, "duration_ms": result.DurationMS,
		}}
	default:
		return providerToolFailure("unknown_tool", "unknown provider tool")
	}
}

func providerToolFailure(code, message string) appbus.CallResponse {
	return appbus.CallResponse{Error: &appbus.CallError{
		Code: code, Message: message,
		Hint: "call providers.list to see the configured providers",
	}}
}

// Old installed provider clients validate the legacy proxy prefix. Preserve
// discovery at their old API entrance while new clients receive canonical URLs.
func summarizeProviderForContext(ctx context.Context, cfg inference.ProviderConfig) providerSummary {
	summary := summarizeProvider(cfg)
	if legacyAPIContext(ctx) {
		summary.ProxyBase = "/v1/providers/" + url.PathEscape(cfg.ID)
	}
	return summary
}

// summarizeProvider maps one stored config onto the sanitized wire type.
func summarizeProvider(cfg inference.ProviderConfig) providerSummary {
	headerKeys := make([]string, 0, len(cfg.ExtraHeaders))
	for name := range cfg.ExtraHeaders {
		headerKeys = append(headerKeys, name)
	}
	sort.Strings(headerKeys)
	return providerSummary{
		ID:             cfg.ID,
		Type:           cfg.Type,
		Name:           cfg.Name,
		BaseURL:        sanitizedProviderBaseURL(cfg.BaseURL),
		Model:          cfg.Model,
		MaxTokens:      cfg.MaxTokens,
		TimeoutSeconds: cfg.TimeoutSeconds,
		HasKey:         cfg.APIKey != "",
		HeaderKeys:     headerKeys,
		ProxyBase:      "/api/v1/providers/" + url.PathEscape(cfg.ID),
	}
}

// sanitizedProviderBaseURL keeps useful endpoint metadata without exposing
// credentials that may have been embedded in a legacy URL. The stored value
// remains untouched and is still used by the proxy itself.
func sanitizedProviderBaseURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	return parsed.String()
}

// setupProviderRoutes registers the provider proxy data plane. Both patterns
// are strictly more specific than the "/v1/" engine passthrough, so pattern
// precedence keeps every existing /v1/<module>/ path byte-identical.
func (s *Server) setupProviderRoutes() {
	registerProviderMethods(s.mux, map[string]http.HandlerFunc{
		"GET " + currentProviderPath: s.handleCurrentProvider,
		"PUT " + currentProviderPath: s.handleCurrentProvider,
	})
	s.mux.HandleFunc("/api/v1/providers/{id}", s.handleProviderProxy)
	s.mux.HandleFunc("/api/v1/providers/{id}/{path...}", s.handleProviderProxy)
}

// providerBaseURL resolves the upstream root: the configured base_url, with
// the same anthropic default the chat client applies to an empty one.
func providerBaseURL(cfg inference.ProviderConfig) string {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" && cfg.Type == "anthropic" {
		return providersAnthropicBaseURL
	}
	if cfg.Type == "ollama" {
		return normalizeOllamaProxyBaseURL(base)
	}
	return base
}

// normalizeOllamaProxyBaseURL keeps the data-plane proxy aligned with the
// native agent client when an older saved preset still contains /v1. It is
// intentionally local to the API package: the agent's normalization helper
// remains an implementation detail rather than expanding its public surface.
func normalizeOllamaProxyBaseURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(strings.ToLower(trimmed), "/v1") {
		trimmed = strings.TrimRight(trimmed[:len(trimmed)-len("/v1")], "/")
	}
	return trimmed
}

// providerRequestRest returns the escaped path after "/api/v1/providers/<id>",
// leading slash included, or "" when the request addressed the id itself.
// Slicing the escaped form keeps percent-encoded segments exactly as the
// caller sent them (PathValue would decode them).
func providerRequestRest(escapedPath string) string {
	const root = "/api/v1/providers/"
	trimmed := strings.TrimPrefix(escapedPath, root)
	if trimmed == escapedPath {
		return ""
	}
	if i := strings.IndexByte(trimmed, '/'); i >= 0 {
		return trimmed[i:]
	}
	return ""
}

func providerIDFromProxyPath(path string) string {
	trimmed := strings.TrimPrefix(path, "/api/v1/providers/")
	if trimmed == path {
		return ""
	}
	id, _, _ := strings.Cut(trimmed, "/")
	return strings.TrimSpace(id)
}

func providerGrantTarget(cfg inference.ProviderConfig) string {
	canonical := strings.Join([]string{
		"provider-scope-v1", cfg.ID, strings.ToLower(strings.TrimSpace(cfg.Type)),
		sanitizedProviderBaseURL(providerBaseURL(cfg)), strings.TrimSpace(cfg.Model),
		strconv.Itoa(providerOutputLimit(cfg)),
	}, "\n")
	digest := sha256.Sum256([]byte(canonical))
	return "providers:" + cfg.ID + ":" + fmt.Sprintf("%x", digest[:16])
}

func providerBudgetContract(cfg inference.ProviderConfig) map[string]interface{} {
	return map[string]interface{}{
		"provider_id": cfg.ID, "provider_name": cfg.Name, "model": cfg.Model,
		"grant_target": providerGrantTarget(cfg), "provider_type": cfg.Type,
		"destination": sanitizedProviderBaseURL(providerBaseURL(cfg)),
		"limits": map[string]interface{}{
			"requests_per_minute": providerAppRPM, "concurrency": providerAppConcurrency,
			"max_request_bytes": providerAppMaxBodyBytes, "max_response_bytes": providerAppMaxResponseBytes,
			"max_output_tokens": providerOutputLimit(cfg), "reserved_units_per_hour": providerAppHourlyUnits,
			// Zero follows provider configuration: wait until completion or cancellation.
			"reserved_units_per_day": providerAppDailyUnits, "max_duration_seconds": cfg.TimeoutSeconds,
		},
	}
}

func (s *Server) providerBudgetSnapshot(app, provider string) map[string]interface{} {
	now := time.Now()
	if s.appBus != nil {
		app = s.appBus.GrantPrincipal(app)
	}
	hourRemaining := int64(providerAppHourlyUnits)
	dayRemaining := int64(providerAppDailyUnits)
	hourReset := int(time.Hour.Seconds())
	dayReset := int((24 * time.Hour).Seconds())
	s.providerQuotaMu.Lock()
	if quota := s.providerQuotas[app+"\x00"+provider]; quota != nil {
		if now.Sub(quota.hourStart) < time.Hour {
			hourRemaining = max(int64(0), int64(providerAppHourlyUnits)-quota.hourUnits)
			hourReset = secondsUntil(quota.hourStart, time.Hour, now)
		}
		if now.Sub(quota.dayStart) < 24*time.Hour {
			dayRemaining = max(int64(0), int64(providerAppDailyUnits)-quota.dayUnits)
			dayReset = secondsUntil(quota.dayStart, 24*time.Hour, now)
		}
	}
	s.providerQuotaMu.Unlock()
	return map[string]interface{}{
		"hour_remaining_units": hourRemaining, "hour_reset_seconds": hourReset,
		"day_remaining_units": dayRemaining, "day_reset_seconds": dayReset,
	}
}

func (s *Server) publishProviderGrantRequired(app string, cfg inference.ProviderConfig) {
	if s.appBus == nil {
		return
	}
	payload := s.providerGrantDetails(app, cfg)
	target := providerGrantTarget(cfg)
	s.appBus.RecordGrantRequest(appbus.GrantRequest{
		Principal: s.appBus.GrantPrincipal(app), App: target, Tool: "infer",
		Title: "Provider-specific AI inference", SideEffects: "write", Details: payload,
	}, func() bool {
		if s.providers == nil {
			return false
		}
		current, ok := s.providers.Store().Get(cfg.ID)
		if !ok || providerGrantTarget(current) != target {
			return false
		}
		// Both provider access paths require a current registered caller. Its
		// lineage and identity epoch are rechecked by the bus itself.
		if s.appRegistry == nil {
			return false
		}
		_, exists := s.appRegistry.Describe(app)
		return exists
	})
}

func (s *Server) providerGrantDetails(app string, cfg inference.ProviderConfig) map[string]interface{} {
	payload := providerBudgetContract(cfg)
	payload["budget"] = s.providerBudgetSnapshot(app, cfg.ID)
	payload["description"] = "Allows this app to send prompt data to exactly this configured provider/model and consume the displayed bounded paid quota. Future providers require a new grant."
	return payload
}

func providerOutputLimit(cfg inference.ProviderConfig) int {
	if cfg.MaxTokens > 0 && cfg.MaxTokens < providerAppMaxOutputTokens {
		return cfg.MaxTokens
	}
	return providerAppMaxOutputTokens
}

func boundedPositiveInteger(value interface{}, limit int) (int, bool) {
	number, ok := value.(float64)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) || number != math.Trunc(number) || number <= 0 || number > float64(limit) {
		return 0, false
	}
	return int(number), true
}

func enforceProviderTokenField(payload map[string]interface{}, field string, limit int) (int, error) {
	if value, ok := payload[field]; ok {
		bounded, valid := boundedPositiveInteger(value, limit)
		if !valid {
			return 0, fmt.Errorf("%s must be an integer between 1 and %d", field, limit)
		}
		return bounded, nil
	}
	payload[field] = limit
	return limit, nil
}

func rejectProviderFields(payload map[string]interface{}, fields ...string) error {
	for _, field := range fields {
		if _, exists := payload[field]; exists {
			return fmt.Errorf("%s is not accepted from app provider requests", field)
		}
	}
	return nil
}

func allowProviderFields(payload map[string]interface{}, fields ...string) error {
	allowed := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		allowed[field] = struct{}{}
	}
	for field := range payload {
		if _, ok := allowed[field]; !ok {
			return fmt.Errorf("provider field %s is not accepted from apps", field)
		}
	}
	return nil
}

func validateTextMessageTree(value interface{}) error {
	allowedKeys := map[string]struct{}{"role": {}, "content": {}, "type": {}, "text": {}, "name": {}}
	allowedRoles := map[string]struct{}{"system": {}, "developer": {}, "user": {}, "assistant": {}}
	allowedTypes := map[string]struct{}{"text": {}, "input_text": {}, "output_text": {}}
	var walk func(interface{}) error
	walk = func(current interface{}) error {
		switch typed := current.(type) {
		case string, nil:
			return nil
		case []interface{}:
			for _, child := range typed {
				if err := walk(child); err != nil {
					return err
				}
			}
			return nil
		case map[string]interface{}:
			for key, child := range typed {
				if _, ok := allowedKeys[key]; !ok {
					return fmt.Errorf("message field %s is not accepted from apps", key)
				}
				switch key {
				case "role":
					role, ok := child.(string)
					if !ok {
						return errors.New("message role must be text")
					}
					if _, ok := allowedRoles[role]; !ok {
						return fmt.Errorf("message role %s is not accepted from apps", role)
					}
				case "type":
					kind, ok := child.(string)
					if !ok {
						return errors.New("message content type must be text")
					}
					if _, ok := allowedTypes[kind]; !ok {
						return fmt.Errorf("message content type %s is not accepted from apps", kind)
					}
				case "content", "text":
					if err := walk(child); err != nil {
						return err
					}
				case "name":
					if _, ok := child.(string); !ok {
						return errors.New("message name must be text")
					}
				}
			}
			return nil
		default:
			return errors.New("messages must contain text-only content")
		}
	}
	return walk(value)
}

func rejectRemoteProviderResources(value interface{}) error {
	forbiddenKeys := map[string]struct{}{
		"file_id": {}, "image_url": {}, "audio_url": {}, "video_url": {},
		"vector_store_ids": {}, "container": {}, "mcp_server": {},
	}
	forbiddenTypes := map[string]struct{}{
		"input_file": {}, "input_image": {}, "image": {}, "document": {},
		"file_search": {}, "web_search": {}, "web_search_preview": {},
		"computer_use_preview": {}, "code_interpreter": {}, "image_generation": {}, "mcp": {},
	}
	var walk func(interface{}) error
	walk = func(current interface{}) error {
		switch typed := current.(type) {
		case map[string]interface{}:
			for key, child := range typed {
				lower := strings.ToLower(strings.TrimSpace(key))
				if _, denied := forbiddenKeys[lower]; denied {
					return fmt.Errorf("remote provider resource field %s is not accepted from apps", key)
				}
				if lower == "type" {
					if kind, ok := child.(string); ok {
						if _, denied := forbiddenTypes[strings.ToLower(strings.TrimSpace(kind))]; denied {
							return fmt.Errorf("provider content type %s is not accepted from apps", kind)
						}
					}
				}
				if err := walk(child); err != nil {
					return err
				}
			}
		case []interface{}:
			for _, child := range typed {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(value)
}

func validateOllamaAppOptions(options map[string]interface{}) error {
	allowed := map[string]struct{}{
		"num_predict": {}, "temperature": {}, "top_k": {}, "top_p": {}, "min_p": {},
		"typical_p": {}, "repeat_last_n": {}, "repeat_penalty": {}, "presence_penalty": {},
		"frequency_penalty": {}, "seed": {}, "stop": {}, "mirostat": {},
		"mirostat_eta": {}, "mirostat_tau": {},
	}
	for name := range options {
		if _, ok := allowed[name]; !ok {
			return fmt.Errorf("Ollama option %s is not accepted from apps", name)
		}
	}
	return nil
}

// prepareProviderAppRequest turns the provider's loose JSON surface into a
// bounded paid operation before a platform credential is attached. Request
// bytes bound input-cost exposure; an explicit output cap prevents provider
// defaults from becoming unlimited, and detached/background generations are
// refused so caller cancellation always owns the upstream lifetime.
func prepareProviderAppRequest(r *http.Request, cfg inference.ProviderConfig) (int64, error) {
	if r.Method != http.MethodPost || !providerInferenceRoute(r.Method, r.URL.Path) {
		return 0, errors.New("provider operation is not approved for app inference")
	}
	if r.URL.RawQuery != "" {
		return 0, errors.New("provider query parameters are not accepted from apps")
	}
	if encoding := strings.TrimSpace(r.Header.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return 0, errors.New("compressed provider requests are not accepted from apps")
	}
	if r.Body == nil {
		return 0, errors.New("provider request body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, providerAppMaxBodyBytes+1))
	if err != nil {
		return 0, errors.New("could not read provider request body")
	}
	_ = r.Body.Close()
	if len(raw) > providerAppMaxBodyBytes {
		return 0, fmt.Errorf("provider request body exceeds %d bytes", providerAppMaxBodyBytes)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return 0, errors.New("provider request body must be one JSON object")
	}
	configuredModel := strings.TrimSpace(cfg.Model)
	if configuredModel == "" {
		return 0, errors.New("apps may use only providers with a configured model")
	}
	if requested, exists := payload["model"]; exists {
		model, ok := requested.(string)
		if !ok || strings.TrimSpace(model) != configuredModel {
			return 0, errors.New("provider request model must exactly match the configured model")
		}
	} else {
		payload["model"] = configuredModel
	}
	for _, premium := range []string{"service_tier", "priority", "processing_priority", "speed"} {
		if _, exists := payload[premium]; exists {
			return 0, fmt.Errorf("%s is not accepted from app provider requests", premium)
		}
	}
	limit := providerOutputLimit(cfg)
	operation := providerRequestRest(r.URL.EscapedPath())
	reservedOutput := 0
	switch operation {
	case "/chat/completions", "/v1/chat/completions":
		if err := allowProviderFields(payload, "model", "messages", "max_tokens", "max_completion_tokens", "n", "stream", "temperature", "top_p", "stop", "presence_penalty", "frequency_penalty", "seed", "response_format", "user", "logprobs", "top_logprobs"); err != nil {
			return 0, err
		}
		if err := rejectProviderFields(payload, "tools", "tool_choice", "parallel_tool_calls", "audio", "modalities", "web_search_options", "store"); err != nil {
			return 0, err
		}
		if err := rejectRemoteProviderResources(payload); err != nil {
			return 0, err
		}
		if err := validateTextMessageTree(payload["messages"]); err != nil {
			return 0, err
		}
		if value, ok := payload["n"]; ok {
			if n, valid := boundedPositiveInteger(value, 1); !valid || n != 1 {
				return 0, errors.New("n must be 1 for app provider requests")
			}
		}
		payload["n"] = 1
		_, modern := payload["max_completion_tokens"]
		_, legacy := payload["max_tokens"]
		if modern && legacy {
			return 0, errors.New("use only one of max_completion_tokens or max_tokens")
		}
		if modern {
			var err error
			reservedOutput, err = enforceProviderTokenField(payload, "max_completion_tokens", limit)
			if err != nil {
				return 0, err
			}
		} else {
			var err error
			reservedOutput, err = enforceProviderTokenField(payload, "max_tokens", limit)
			if err != nil {
				return 0, err
			}
		}
	case "/responses", "/v1/responses":
		if err := allowProviderFields(payload, "model", "input", "instructions", "max_output_tokens", "stream", "temperature", "top_p", "text", "user", "background"); err != nil {
			return 0, err
		}
		if err := rejectProviderFields(payload, "tools", "tool_choice", "prompt", "conversation", "previous_response_id", "store", "include"); err != nil {
			return 0, err
		}
		if err := rejectRemoteProviderResources(payload); err != nil {
			return 0, err
		}
		if input, exists := payload["input"]; exists {
			if err := validateTextMessageTree(input); err != nil {
				return 0, err
			}
		}
		if background, ok := payload["background"].(bool); ok && background {
			return 0, errors.New("background provider jobs are not accepted from apps")
		}
		var err error
		reservedOutput, err = enforceProviderTokenField(payload, "max_output_tokens", limit)
		if err != nil {
			return 0, err
		}
	case "/v1/messages":
		if err := allowProviderFields(payload, "model", "messages", "max_tokens", "system", "temperature", "top_p", "top_k", "stop_sequences", "stream", "metadata"); err != nil {
			return 0, err
		}
		if err := rejectProviderFields(payload, "tools", "tool_choice", "mcp_servers"); err != nil {
			return 0, err
		}
		if err := rejectRemoteProviderResources(payload); err != nil {
			return 0, err
		}
		if err := validateTextMessageTree(payload["messages"]); err != nil {
			return 0, err
		}
		if system, exists := payload["system"]; exists {
			if err := validateTextMessageTree(system); err != nil {
				return 0, err
			}
		}
		var err error
		reservedOutput, err = enforceProviderTokenField(payload, "max_tokens", limit)
		if err != nil {
			return 0, err
		}
	case "/api/chat", "/api/generate":
		allowed := []string{"model", "options", "stream", "format"}
		if strings.HasSuffix(operation, "/chat") {
			allowed = append(allowed, "messages")
		} else {
			allowed = append(allowed, "prompt", "system", "template", "raw")
		}
		if err := allowProviderFields(payload, allowed...); err != nil {
			return 0, err
		}
		if err := rejectProviderFields(payload, "tools", "keep_alive", "images"); err != nil {
			return 0, err
		}
		options, ok := payload["options"].(map[string]interface{})
		if !ok {
			if payload["options"] != nil {
				return 0, errors.New("options must be a JSON object")
			}
			options = make(map[string]interface{})
			payload["options"] = options
		}
		if err := validateOllamaAppOptions(options); err != nil {
			return 0, err
		}
		if messages, exists := payload["messages"]; exists {
			if err := validateTextMessageTree(messages); err != nil {
				return 0, err
			}
		}
		for _, field := range []string{"prompt", "system", "template"} {
			if value, exists := payload[field]; exists {
				if _, ok := value.(string); !ok {
					return 0, fmt.Errorf("%s must be text", field)
				}
			}
		}
		var err error
		reservedOutput, err = enforceProviderTokenField(options, "num_predict", limit)
		if err != nil {
			return 0, err
		}
	default:
		return 0, errors.New("provider operation is not approved for app inference")
	}
	bounded, err := json.Marshal(payload)
	if err != nil || len(bounded) > providerAppMaxBodyBytes {
		return 0, errors.New("bounded provider request could not be encoded")
	}
	r.Body = io.NopCloser(bytes.NewReader(bounded))
	r.ContentLength = int64(len(bounded))
	r.Header.Del("Content-Encoding")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Content-Length", strconv.Itoa(len(bounded)))
	// One input byte reserves one conservative token-unit; output is reserved
	// at the exact enforced maximum. We never reconcile downward from
	// provider-reported usage because an upstream response is not a trusted
	// accounting authority.
	return int64(len(raw) + reservedOutput), nil
}

func secondsUntil(start time.Time, window time.Duration, now time.Time) int {
	remaining := start.Add(window).Sub(now)
	seconds := int((remaining + time.Second - 1) / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func (s *Server) acquireProviderAppQuota(app, provider string, reservedUnits int64) (func(), *providerQuotaDenial, bool) {
	now := time.Now()
	key := app + "\x00" + provider
	s.providerQuotaMu.Lock()
	if s.providerQuotas == nil {
		s.providerQuotas = make(map[string]*providerAppQuota)
	}
	quota := s.providerQuotas[key]
	created := quota == nil
	if quota == nil {
		quota = &providerAppQuota{minuteStart: now, hourStart: now, dayStart: now}
		s.providerQuotas[key] = quota
	} else if now.Sub(quota.minuteStart) >= time.Minute {
		// The request window rolls independently of in-flight work. Replacing
		// the object here would forget old streams and let every minute add a
		// fresh concurrency allowance.
		quota.minuteStart = now
		quota.requests = 0
	}
	if now.Sub(quota.hourStart) >= time.Hour {
		quota.hourStart = now
		quota.hourUnits = 0
	}
	if now.Sub(quota.dayStart) >= 24*time.Hour {
		quota.dayStart = now
		quota.dayUnits = 0
	}
	if quota.active >= providerAppConcurrency {
		s.providerQuotaMu.Unlock()
		return nil, &providerQuotaDenial{Reason: "provider concurrency limit exceeded", ResetSeconds: 1}, false
	}
	if quota.requests >= providerAppRPM {
		reset := secondsUntil(quota.minuteStart, time.Minute, now)
		s.providerQuotaMu.Unlock()
		return nil, &providerQuotaDenial{Reason: "provider requests-per-minute limit exceeded", ResetSeconds: reset}, false
	}
	hourRemaining := int64(providerAppHourlyUnits) - quota.hourUnits
	dayRemaining := int64(providerAppDailyUnits) - quota.dayUnits
	if reservedUnits <= 0 || reservedUnits > hourRemaining {
		reset := secondsUntil(quota.hourStart, time.Hour, now)
		s.providerQuotaMu.Unlock()
		return nil, &providerQuotaDenial{Reason: "provider hourly reserved-token budget exceeded", ResetSeconds: reset, RemainingUnits: max(int64(0), hourRemaining)}, false
	}
	if reservedUnits > dayRemaining {
		reset := secondsUntil(quota.dayStart, 24*time.Hour, now)
		s.providerQuotaMu.Unlock()
		return nil, &providerQuotaDenial{Reason: "provider daily reserved-token budget exceeded", ResetSeconds: reset, RemainingUnits: max(int64(0), dayRemaining)}, false
	}
	quota.requests++
	quota.hourUnits += reservedUnits
	quota.dayUnits += reservedUnits
	if err := s.saveProviderQuotasLocked(); err != nil {
		quota.requests--
		quota.hourUnits -= reservedUnits
		quota.dayUnits -= reservedUnits
		if created && quota.requests == 0 && quota.active == 0 && quota.hourUnits == 0 && quota.dayUnits == 0 {
			delete(s.providerQuotas, key)
		}
		s.providerQuotaMu.Unlock()
		return nil, &providerQuotaDenial{Reason: "provider quota reservation could not be persisted", ResetSeconds: 1}, false
	}
	quota.active++
	s.providerQuotaMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.providerQuotaMu.Lock()
			if current := s.providerQuotas[key]; current == quota && quota.active > 0 {
				quota.active--
			}
			s.providerQuotaMu.Unlock()
		})
	}, nil, true
}

func (s *Server) acquireProviderBodyAdmission(app, provider string) (func(), bool) {
	key := app + "\x00" + provider
	s.providerAdmissionMu.Lock()
	if s.providerAdmissions == nil {
		s.providerAdmissions = make(map[string]int)
	}
	if s.providerAdmissions[key] >= providerAppConcurrency {
		s.providerAdmissionMu.Unlock()
		return nil, false
	}
	s.providerAdmissions[key]++
	s.providerAdmissionMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.providerAdmissionMu.Lock()
			if s.providerAdmissions[key] <= 1 {
				delete(s.providerAdmissions, key)
			} else {
				s.providerAdmissions[key]--
			}
			s.providerAdmissionMu.Unlock()
		})
	}, true
}

type boundedProviderResponseBody struct {
	body      io.ReadCloser
	remaining int64
}

func (b *boundedProviderResponseBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		var probe [1]byte
		n, err := b.body.Read(probe[:])
		if n > 0 {
			_ = b.body.Close()
			return 0, errProviderResponseTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.body.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedProviderResponseBody) Close() error { return b.body.Close() }

type providerRoundTripperFunc func(*http.Request) (*http.Response, error)

func (roundTrip providerRoundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func applyProviderCredentials(headers http.Header, cfg inference.ProviderConfig) {
	headers.Del("Authorization")
	headers.Del("Proxy-Authorization")
	headers.Del("X-Api-Key")
	headers.Del("Cookie")
	headers.Del(appTokenHeader)
	headers.Del("Origin")
	headers.Del("Referer")
	switch cfg.Type {
	case "anthropic":
		headers.Set("x-api-key", cfg.APIKey)
		if headers.Get("anthropic-version") == "" {
			headers.Set("anthropic-version", providersAnthropicVersion)
		}
	default: // "openai", native "ollama", and compatible services
		if cfg.APIKey != "" {
			headers.Set("Authorization", "Bearer "+cfg.APIKey)
		}
	}
	for name, value := range cfg.ExtraHeaders {
		headers.Set(name, value)
	}
}

func (s *Server) revalidateProviderAppDispatch(r *http.Request, caller string, admitted inference.ProviderConfig) (inference.ProviderConfig, error) {
	if s.credentialAppForRequest(r) != caller {
		return inference.ProviderConfig{}, errors.New("app token expired or was revoked before provider dispatch")
	}
	current, ok := s.providers.Store().Get(admitted.ID)
	if !ok || providerGrantTarget(current) != providerGrantTarget(admitted) {
		return inference.ProviderConfig{}, errors.New("provider configuration changed after authorization")
	}
	if denied := s.appBus.AuthorizeAppToolWithScopedGrant(caller, "providers", "infer"); denied != nil {
		return inference.ProviderConfig{}, errors.New(denied.Message)
	}
	if !s.appBus.Grants().Allowed(s.appBus.GrantPrincipal(caller), providerGrantTarget(current), "infer") {
		s.publishProviderGrantRequired(caller, current)
		return inference.ProviderConfig{}, errors.New("this provider/model grant is no longer active")
	}
	return current, nil
}

// handleProviderProxy forwards one request to the configured provider. The
// upstream sees the path after the provider id joined onto the configured
// base_url, query and body verbatim; the caller receives status, headers and
// body as they arrive (FlushInterval -1 flushes every chunk, so SSE streams
// pass through unbuffered).
func (s *Server) handleProviderProxy(w http.ResponseWriter, r *http.Request) {
	if s.providers == nil {
		jsonErr(w, "provider proxy is unavailable", http.StatusServiceUnavailable)
		return
	}
	cfg, ok := s.providers.Store().Get(r.PathValue("id"))
	if !ok {
		jsonErr(w, "provider is not configured", http.StatusNotFound)
		return
	}
	callerApp := s.credentialAppForRequest(r)
	if strings.TrimSpace(r.Header.Get(appTokenHeader)) != "" && callerApp == "" {
		jsonErr(w, "invalid or expired app token", http.StatusUnauthorized)
		return
	}
	if callerApp != "" {
		if !providerInferenceRoute(r.Method, r.URL.Path) || s.appBus == nil {
			jsonErr(w, "app credential is not authorized for this provider operation", http.StatusForbidden)
			return
		}
		if denied := s.appBus.AuthorizeAppToolWithScopedGrant(callerApp, "providers", "infer"); denied != nil {
			jsonErr(w, denied.Message, http.StatusForbidden)
			return
		}
		if !s.appBus.Grants().Allowed(s.appBus.GrantPrincipal(callerApp), providerGrantTarget(cfg), "infer") {
			s.publishProviderGrantRequired(callerApp, cfg)
			jsonErr(w, "this provider/model requires an explicit provider-specific grant", http.StatusForbidden)
			return
		}
		releaseAdmission, admitted := s.acquireProviderBodyAdmission(s.appBus.GrantPrincipal(callerApp), cfg.ID)
		if !admitted {
			w.Header().Set("Retry-After", "1")
			jsonErr(w, "provider request body admission limit exceeded", http.StatusTooManyRequests)
			return
		}
		defer releaseAdmission()
		reservedUnits, err := prepareProviderAppRequest(r, cfg)
		if err != nil {
			status := http.StatusBadRequest
			if strings.Contains(err.Error(), "exceeds") {
				status = http.StatusRequestEntityTooLarge
			}
			jsonErr(w, err.Error(), status)
			return
		}
		cfg, err = s.revalidateProviderAppDispatch(r, callerApp, cfg)
		if err != nil {
			jsonErr(w, err.Error(), http.StatusForbidden)
			return
		}
		quotaCaller := s.appBus.GrantPrincipal(callerApp)
		release, denial, allowed := s.acquireProviderAppQuota(quotaCaller, cfg.ID, reservedUnits)
		if !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(denial.ResetSeconds))
			w.Header().Set("X-Multidex-Quota-Remaining", strconv.FormatInt(denial.RemainingUnits, 10))
			w.Header().Set("X-Multidex-Quota-Reset", strconv.Itoa(denial.ResetSeconds))
			jsonStatus(w, http.StatusTooManyRequests, map[string]interface{}{
				"error": denial.Reason, "remaining_units": denial.RemainingUnits,
				"reset_seconds": denial.ResetSeconds,
			})
			return
		}
		// ReverseProxy does not return until a streaming body finishes or the
		// caller context is cancelled. The slot therefore covers real upstream
		// concurrency and is reconciled on every completion path.
		defer release()
		cfg, err = s.revalidateProviderAppDispatch(r, callerApp, cfg)
		if err != nil {
			jsonErr(w, err.Error(), http.StatusForbidden)
			return
		}
	}
	base := providerBaseURL(cfg)
	outURL, err := url.Parse(strings.TrimRight(base, "/") + providerRequestRest(r.URL.EscapedPath()))
	if err != nil || outURL.Scheme == "" || outURL.Host == "" {
		jsonErr(w, "provider has no usable base_url", http.StatusBadGateway)
		return
	}
	outURL.RawQuery = r.URL.RawQuery
	transport := http.RoundTripper(inference.ProviderTransport())
	if callerApp != "" {
		baseTransport := transport
		admittedConfig := cfg
		transport = providerRoundTripperFunc(func(outbound *http.Request) (*http.Response, error) {
			if s.providerBeforeTransport != nil {
				s.providerBeforeTransport()
			}
			releaseIdentity, leaseErr := s.appBus.AcquireAppIdentityLease(callerApp, "providers")
			if leaseErr != nil {
				return nil, leaseErr
			}
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(releaseIdentity) }
			current, revalidateErr := s.revalidateProviderAppDispatch(r, callerApp, admittedConfig)
			if revalidateErr != nil {
				release()
				return nil, revalidateErr
			}
			// Credentials are attached only after the transport-bound verdict.
			// WroteRequest releases the identity lease once headers/body reached
			// the socket; a long response/prefill does not block uninstall.
			applyProviderCredentials(outbound.Header, current)
			trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { release() }}
			outbound = outbound.WithContext(httptrace.WithClientTrace(outbound.Context(), trace))
			response, roundTripErr := baseTransport.RoundTrip(outbound)
			release()
			return response, roundTripErr
		})
	}

	proxy := &httputil.ReverseProxy{
		// The shared streaming transport: bounded dial and TLS handshake,
		// environment proxy honored, and deliberately no response-header
		// timeout — a provider may stay silent for a long prefill.
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = outURL
			pr.Out.Host = outURL.Host
			headers := pr.Out.Header
			if callerApp != "" {
				// App traffic gets a new allowlisted header set. Caller-supplied
				// project/org/beta/routing headers could select a different paid
				// account or enable provider features that the body policy denies.
				headers = make(http.Header)
				headers.Set("Content-Type", "application/json")
				if accept := strings.TrimSpace(pr.In.Header.Get("Accept")); accept == "application/json" || accept == "text/event-stream" {
					headers.Set("Accept", accept)
				}
				pr.Out.Header = headers
			}
			// Admin/CLI traffic has already passed the remote-admin boundary and
			// retains the unrestricted proxy contract. App credentials are added
			// later by the transport-bound final verdict above.
			if callerApp == "" {
				applyProviderCredentials(headers, cfg)
			}
		},
		// Provider responses are served from the local Multidex origin. Do not
		// let an upstream API mutate persistent state or transport policy for
		// that origin; none of these headers are part of model API payloads.
		ModifyResponse: func(response *http.Response) error {
			for _, name := range []string{
				"Alt-Svc",
				"Clear-Site-Data",
				"NEL",
				"Report-To",
				"Reporting-Endpoints",
				"Set-Cookie",
				"Strict-Transport-Security",
			} {
				response.Header.Del(name)
			}
			if callerApp != "" {
				if response.ContentLength > providerAppMaxResponseBytes {
					return errProviderResponseTooLarge
				}
				response.Body = &boundedProviderResponseBody{body: response.Body, remaining: providerAppMaxResponseBytes}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// Reached only while the response has not started; a mid-stream
			// failure can only abort the connection.
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				jsonErr(w, "provider request exceeded the configured timeout_seconds", http.StatusGatewayTimeout)
			case errors.Is(err, context.Canceled):
				// The caller went away; there is nobody left to answer.
			case errors.Is(err, errProviderResponseTooLarge):
				jsonErr(w, "provider response exceeded the app byte limit", http.StatusBadGateway)
			default:
				jsonErr(w, "provider request failed", http.StatusBadGateway)
			}
		},
	}

	// The outbound context IS the caller's request context, so a client
	// disconnect cancels the upstream call. The only added bound is the
	// provider's own explicitly configured timeout_seconds.
	ctx := r.Context()
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}
