// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/multidex/internal/inference"
)

const agentCatalogPath = "/api/v1/agent/catalog"

// This picker is the read-only companion of agent instances, not the provider
// proxy or provider configuration API. Its types cannot carry credentials,
// installation paths, endpoint URLs, account identity or raw probe diagnostics.
type agentCatalogEntry struct {
	ID           string                   `json:"id"`
	Name         string                   `json:"name"`
	Kind         string                   `json:"kind"`
	Surface      string                   `json:"surface,omitempty"`
	AgentMode    string                   `json:"agent_mode"`
	Model        string                   `json:"model,omitempty"`
	Available    bool                     `json:"available"`
	State        string                   `json:"state"`
	Capabilities agentCatalogCapabilities `json:"capabilities"`
}

type agentCatalogCapabilities struct {
	ModelCatalog   bool `json:"model_catalog"`
	NativeSessions bool `json:"native_sessions"`
	NativeCatalog  bool `json:"native_catalog"`
	NativeHistory  bool `json:"native_history"`
	NativeImport   bool `json:"native_import"`
}

// Read-only seams keep route and credential tests independent of installed
// agents, local runtimes and the user's provider store.
type agentCatalogSource struct {
	providers func() []inference.ProviderConfig
	cli       func(context.Context) []inference.CLIAgent
	local     func(context.Context) []inference.LocalServer
	builtin   func(context.Context) inference.BuiltinStatus
	models    func(context.Context, string, string) (inference.ProviderModelCatalog, error)
	devices   func() []deviceModel // models of the owner's other devices
}

func (s *Server) registerAgentCatalogRoutes(routes map[string]http.HandlerFunc, prefix string) {
	source := agentCatalogSource{
		providers: func() []inference.ProviderConfig { return s.providers.Store().Load().Providers },
		cli:       inference.CLIAgentsSnapshot, local: inference.ProbeLocalServers, builtin: inference.BuiltinCombinedStatus,
		models: func(ctx context.Context, provider, model string) (inference.ProviderModelCatalog, error) {
			return s.providers.DescribeModels(ctx, provider, model)
		},
		devices: func() []deviceModel { return s.plexus.offers.list() },
	}
	for pattern, handler := range s.agentCatalogRoutes(source) {
		routes[strings.Replace(pattern, agentCatalogPath, prefix+"/catalog", 1)] = handler
	}
}

func isAgentCatalogRoute(method, path string) bool {
	if method != http.MethodGet {
		return false
	}
	if path == agentCatalogPath {
		return true
	}
	parts := strings.Split(strings.TrimPrefix(path, agentCatalogPath+"/"), "/")
	return strings.HasPrefix(path, agentCatalogPath+"/") && len(parts) == 2 && validCatalogProvider(parts[0]) && parts[1] == "models"
}

func validCatalogProvider(value string) bool {
	kind, id, ok := strings.Cut(value, ":")
	return ok && (kind == "api" || kind == "local" || kind == "builtin" || kind == "cli" || kind == "device") && id != "" && id != "." && id != ".." &&
		len(value) <= 256 && utf8.ValidString(value) && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "/\\\r\n\x00")
}

func (s *Server) agentCatalogRoutes(source agentCatalogSource) map[string]http.HandlerFunc {
	wrap := func(handler func(*http.Request) (any, int)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			owner, ok := s.instanceOwner(w, r)
			if !ok {
				return
			}
			if s.providers == nil {
				jsonErr(w, "agent catalog is unavailable", http.StatusServiceUnavailable)
				return
			}
			// Discovery may await a runtime. Revalidate before publishing its result.
			token := strings.TrimSpace(r.Header.Get(appTokenHeader))
			result, status := handler(r)
			if !s.instanceCredentialCurrent(w, r, owner, token) {
				return
			}
			jsonStatus(w, status, result)
		}
	}
	return map[string]http.HandlerFunc{
		"GET " + agentCatalogPath: wrap(func(r *http.Request) (any, int) {
			entries := []agentCatalogEntry{}
			for _, kind := range []string{"builtin", "api", "local", "cli", "device"} {
				entries = append(entries, source.entries(r.Context(), kind)...)
			}
			return map[string]any{"providers": entries}, http.StatusOK
		}),
		"GET " + agentCatalogPath + "/{provider}/models": wrap(func(r *http.Request) (any, int) {
			provider, model := r.PathValue("provider"), r.URL.Query().Get("model")
			if !validCatalogProvider(provider) || len(model) > 256 || !utf8.ValidString(model) || strings.TrimSpace(model) != model || strings.ContainsAny(model, "\r\n\x00") {
				return map[string]string{"error": "invalid provider or model"}, http.StatusBadRequest
			}
			kind, _, _ := strings.Cut(provider, ":")
			var entry *agentCatalogEntry
			for _, candidate := range source.entries(r.Context(), kind) {
				if candidate.ID == provider {
					entry = &candidate
					break
				}
			}
			if entry == nil {
				return map[string]string{"error": "provider is not in the agent catalog"}, http.StatusNotFound
			}
			if !entry.Capabilities.ModelCatalog {
				return map[string]string{"error": "this route does not expose a model catalog"}, http.StatusConflict
			}
			catalog, err := source.models(r.Context(), provider, model)
			if err != nil {
				// Upstream HTTP errors can contain configured URLs or raw bodies.
				return map[string]string{"error": "model catalog is unavailable; check the provider in Multidex"}, http.StatusBadGateway
			}
			if catalog.Effort.Error != "" {
				catalog.Effort.Error = "model effort discovery is unavailable"
			}
			return catalog, http.StatusOK
		}),
	}
}

func (source agentCatalogSource) entries(ctx context.Context, kind string) []agentCatalogEntry {
	entries := []agentCatalogEntry{}
	add := func(entry agentCatalogEntry) {
		if validCatalogProvider(entry.ID) {
			entries = append(entries, entry)
		}
	}
	switch kind {
	case "api":
		for _, provider := range source.providers() {
			add(agentCatalogEntry{ID: "api:" + provider.ID, Name: provider.Name, Kind: kind, AgentMode: "own", Model: provider.Model,
				Available: true, State: "configured", Capabilities: agentCatalogCapabilities{ModelCatalog: true}})
		}
	case "local":
		for _, server := range source.local(ctx) {
			state := "offline"
			if server.Alive {
				state = "online"
			}
			add(agentCatalogEntry{ID: "local:" + server.ID, Name: server.Name, Kind: kind, AgentMode: "own", Available: server.Alive, State: state,
				Capabilities: agentCatalogCapabilities{ModelCatalog: true}})
		}
	case "device":
		if source.devices == nil {
			break
		}
		for _, m := range source.devices() {
			state := "offline"
			if m.Online {
				state = "online"
			}
			add(agentCatalogEntry{ID: m.ID, Name: m.Name + " · " + m.Device, Kind: kind, AgentMode: "own", Available: m.Online, State: state,
				Capabilities: agentCatalogCapabilities{ModelCatalog: true}})
		}
	case "builtin":
		builtin := source.builtin(ctx)
		for _, variant := range builtin.Variants {
			add(agentCatalogEntry{ID: "builtin:" + variant.ID, Name: variant.Label, Kind: kind, AgentMode: "own",
				Available: builtin.Alive && variant.State == "loaded", State: variant.State})
		}
		if len(builtin.Variants) == 0 && builtin.ID != "" {
			add(agentCatalogEntry{ID: "builtin:" + builtin.ID, Name: builtin.Name, Kind: kind, AgentMode: "own", Model: builtin.Model,
				Available: builtin.Alive && builtin.State == "loaded", State: builtin.State})
		}
	case "cli":
		for _, agent := range source.cli(ctx) {
			if !agent.Detected || !agent.Supported || (agent.Surface != "" && agent.Surface != agentkit.SurfaceCLI) {
				continue
			}
			native := agent.ID == "codex" || agent.ID == "claude" || agent.ID == "agy" || agent.ID == "cursor"
			isACP := agent.Protocol == agentkit.ProtocolACP && inference.IsKnownACPAgent(agent.ID)
			if !native && !isACP {
				continue
			}
			add(agentCatalogEntry{ID: "cli:" + agent.ID, Name: agent.Name, Kind: kind, Surface: string(agent.Surface), AgentMode: "external", Available: true, State: "detected",
				Capabilities: agentCatalogCapabilities{
					ModelCatalog:   agent.ModelsSupported || agentkit.SupportsModelDiscovery(agent.Kind) || isACP,
					NativeSessions: native || isACP,
					NativeCatalog:  native, NativeHistory: false, NativeImport: native,
				}})
		}
	}
	return entries
}
