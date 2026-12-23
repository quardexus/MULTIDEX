// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/agentkit"
)

// ValidateEffort validates a request without inference. Native agents require
// confirmed model capabilities; HTTP adapters accept their documented dialect.
// Model-specific API restrictions remain authoritative server errors, never a
// reason to silently downgrade effort or retry with thinking disabled.
func (r *Registry) ValidateEffort(ctx context.Context, providerID, model, effort string) error {
	if effort == "" {
		return ctx.Err()
	}
	provider, err := r.Resolve(ctx, providerID, model)
	if err != nil {
		return err
	}
	return r.configureEffort(ctx, provider, effort)
}

func (r *Registry) configureEffort(ctx context.Context, provider ChatProvider, effort string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	unsupported := func() error {
		return fmt.Errorf("effort %q is unsupported for provider %q and its selected model", effort, provider.Label())
	}
	switch p := provider.(type) {
	case *deviceProvider:
		return nil // checked where the model runs
	case *cliProvider:
		if effort != "" {
			if p.protocol != agentkit.ProtocolACP {
				if err := agentkit.ValidateEffort(agentkit.Kind(p.kind), effort); err != nil {
					return err
				}
			}
			catalog, err := r.DescribeModels(ctx, "cli:"+p.kind, p.model)
			if err != nil {
				return err
			}
			if catalog.Effort.Source != "model" {
				return fmt.Errorf("cannot verify effort %q for the selected model; refresh model capabilities or choose the native default effort", effort)
			}
			accepted := false
			for _, option := range catalog.Effort.Options {
				accepted = accepted || option.ID == effort
			}
			if !accepted {
				return fmt.Errorf("%w: model %q does not support effort %q", agentkit.ErrInvalidEffort, catalog.Effort.Model, effort)
			}
		}
		p.effort = effort
		return nil
	case *anthropicProvider:
		if effort != "" && !effortIn(effort, effortLevelsForDialect("anthropic")...) {
			return unsupported()
		}
		p.effort = effort
		return nil
	case *openAIProvider:
		if effort == "" {
			p.effort = ""
			return nil
		}
		switch openAIEffortDialect(p.cfg.BaseURL) {
		case "openai":
			if !effortIn(effort, effortLevelsForDialect("openai")...) {
				return unsupported()
			}
		case "gemini":
			if !effortIn(effort, effortLevelsForDialect("gemini")...) {
				return unsupported()
			}
		case "openrouter":
			raw, err := r.readEffortMetadata(ctx, p.cfg, "openrouter")
			if err != nil {
				return fmt.Errorf("cannot verify model effort support: %w", err)
			}
			if !openRouterAcceptsEffort(raw, p.cfg.Model, effort) {
				return unsupported()
			}
		default:
			return unsupported()
		}
		p.effort = effort
		return nil
	case *ollamaProvider:
		if effort == "" {
			p.effort = ""
			return nil
		}
		raw, err := r.readEffortMetadata(ctx, p.cfg, "ollama")
		if err != nil {
			return fmt.Errorf("cannot verify model effort support: %w", err)
		}
		if !ollamaAcceptsEffort(raw, effort) {
			return unsupported()
		}
		p.effort = effort
		return nil
	default:
		if effort != "" {
			return unsupported()
		}
		return nil
	}
}

func effortIn(value string, choices ...string) bool {
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}

// These are adapter-level accepted values, not per-model capability claims.
// Discovery and validation share this list; neither chooses an effort itself.
func effortLevelsForDialect(dialect string) []string {
	switch dialect {
	case "anthropic":
		return []string{"low", "medium", "high", "xhigh", "max"}
	case "openai", "openrouter":
		return []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
	case "gemini":
		return []string{"none", "minimal", "low", "medium", "high"}
	default:
		return nil
	}
}

func openAIEffortDialect(base string) string {
	if isOfficialOpenAIUsageEndpoint(base) {
		return "openai"
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Port() != "" && u.Port() != "443" {
		return ""
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	if u.Hostname() == "generativelanguage.googleapis.com" && (path == "/v1beta/openai" || path == "/v1/openai") {
		return "gemini"
	}
	if u.Hostname() == "openrouter.ai" && path == "/api/v1" {
		return "openrouter"
	}
	return ""
}

func (p *openAIProvider) applyEffort(payload map[string]interface{}) {
	if p.effort == "" {
		return
	}
	switch openAIEffortDialect(p.cfg.BaseURL) {
	case "openrouter":
		payload["reasoning"] = map[string]string{"effort": p.effort}
	case "openai", "gemini":
		payload["reasoning_effort"] = p.effort
	}
	if openAIEffortDialect(p.cfg.BaseURL) == "openai" {
		if cap, exists := payload["max_tokens"]; exists {
			payload["max_completion_tokens"] = cap
			delete(payload, "max_tokens")
		}
		// Only documented reasoning-model families disallow these profile
		// presets. Other models/dialects keep their existing sampling settings.
		model := p.cfg.Model
		if p.effort != "none" && (strings.HasPrefix(model, "gpt-5") || strings.HasPrefix(model, "gpt-6") || modelFamily(model, "o1") || modelFamily(model, "o3") || modelFamily(model, "o4")) {
			delete(payload, "temperature")
			delete(payload, "top_p")
			delete(payload, "seed")
		}
	}
}

func modelFamily(model, family string) bool {
	return model == family || strings.HasPrefix(model, family+"-")
}

// Discovery facts are scoped to the complete route/auth/model configuration,
// bounded in size and lifetime, and never persisted. The omission of capability
// metadata is not evidence of support on older Ollama/OpenRouter servers.
type effortMetadataEntry struct {
	raw   []byte
	until time.Time
}
type effortMetadataCache struct {
	mu      sync.Mutex
	entries map[[32]byte]effortMetadataEntry
}

func (r *Registry) readEffortMetadata(ctx context.Context, cfg ProviderConfig, dialect string) ([]byte, error) {
	return r.effortMetadata.read(ctx, cfg, dialect)
}

func (cache *effortMetadataCache) read(ctx context.Context, cfg ProviderConfig, dialect string) ([]byte, error) {
	identity, _ := json.Marshal(struct {
		Config  ProviderConfig
		Dialect string
	}{cfg, dialect})
	key := sha256.Sum256(identity)
	cache.mu.Lock()
	entry, ok := cache.entries[key]
	cache.mu.Unlock()
	if ok && time.Now().Before(entry.until) {
		return entry.raw, nil
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	method, endpoint := http.MethodGet, strings.TrimRight(cfg.BaseURL, "/")+"/models"
	var body io.Reader
	if dialect == "ollama" {
		method, endpoint = http.MethodPost, normalizeOllamaBaseURL(cfg.BaseURL)+"/api/show"
		raw, _ := json.Marshal(map[string]string{"model": cfg.Model})
		body = bytes.NewReader(raw)
	}
	if dialect == "anthropic" {
		endpoint = strings.TrimRight(cfg.BaseURL, "/") + "/v1/models/" + url.PathEscape(cfg.Model)
	}
	req, err := http.NewRequestWithContext(probe, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	applyOllamaHeaders(req, cfg.APIKey, cfg.ExtraHeaders)
	if dialect == "anthropic" {
		req.Header.Del("Authorization")
		req.Header.Set("x-api-key", cfg.APIKey)
		req.Header.Set("anthropic-version", anthropicVersion)
		for key, value := range cfg.ExtraHeaders {
			req.Header.Set(key, value)
		}
	}
	resp, err := providerHTTPClient.Do(req)
	if err != nil {
		return nil, providerTransportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, apiError(cfg.Name, resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if err != nil || len(raw) > 8<<20 || !json.Valid(raw) {
		return nil, fmt.Errorf("invalid effort capability response")
	}
	cache.mu.Lock()
	if cache.entries == nil {
		cache.entries = make(map[[32]byte]effortMetadataEntry)
	}
	if len(cache.entries) >= 64 {
		for k, old := range cache.entries {
			if !time.Now().Before(old.until) {
				delete(cache.entries, k)
			}
		}
		if len(cache.entries) >= 64 {
			for k := range cache.entries {
				delete(cache.entries, k)
				break
			}
		}
	}
	cache.entries[key] = effortMetadataEntry{raw: raw, until: time.Now().Add(time.Minute)}
	cache.mu.Unlock()
	return raw, nil
}

func ollamaAcceptsEffort(raw []byte, effort string) bool {
	var response struct {
		Thinking struct {
			Values []json.RawMessage `json:"values"`
		} `json:"thinking"`
	}
	if json.Unmarshal(raw, &response) != nil || effort == "" {
		return false
	}
	for _, value := range response.Thinking.Values {
		var level string
		if json.Unmarshal(value, &level) == nil && level == effort {
			return true
		}
	}
	return false
}

func openRouterAcceptsEffort(raw []byte, model, effort string) bool {
	if !effortIn(effort, effortLevelsForDialect("openrouter")...) {
		return false
	}
	var response struct {
		Data []struct {
			ID        string `json:"id"`
			Reasoning *struct {
				Supported json.RawMessage `json:"supported_efforts"`
				Mandatory bool            `json:"mandatory"`
			} `json:"reasoning"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return false
	}
	matched, accepted := 0, false
	for _, item := range response.Data {
		if item.ID != model {
			continue
		}
		matched++
		if item.Reasoning == nil || item.Reasoning.Mandatory && effort == "none" {
			continue
		}
		if bytes.Equal(bytes.TrimSpace(item.Reasoning.Supported), []byte("null")) {
			accepted = true
			continue
		}
		var levels []string
		if json.Unmarshal(item.Reasoning.Supported, &levels) == nil {
			accepted = effortIn(effort, levels...)
		}
	}
	return matched == 1 && accepted
}
