// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/quardexus/multidex/internal/appbus"
)

const apiV1 = "/api/v1"

type originalAPIPathKey struct{}

// canonicalAPIPath is intentionally limited to host-owned namespaces. Native
// app documents, their private endpoints and upstream model APIs are not ours
// to version. Aliases dispatch in process: a POST is never redirected/replayed.
func canonicalAPIPath(path string) string {
	if path == "/api/v1.0" || strings.HasPrefix(path, "/api/v1.0/") {
		return apiV1 + strings.TrimPrefix(path, "/api/v1.0")
	}
	if path == "/health" {
		return apiV1 + "/health"
	}
	if path == "/v1/providers" || strings.HasPrefix(path, "/v1/providers/") {
		return apiV1 + strings.TrimPrefix(path, "/v1")
	}
	if strings.HasPrefix(path, "/debug/") {
		return apiV1 + path
	}
	if strings.HasPrefix(path, "/api/") {
		group, _, _ := strings.Cut(strings.TrimPrefix(path, "/api/"), "/")
		switch group {
		case "agent", "app-frames", "auth", "bus", "debug-ui", "events", "mcp", "module-groups", "modules", "p2p", "self", "settings", "sharing", "status", "store", "update", "version":
			return apiV1 + strings.TrimPrefix(path, "/api")
		}
	}
	return path
}

func normalizeAPIRequest(r *http.Request) *http.Request {
	path := canonicalAPIPath(r.URL.Path)
	if path == r.URL.Path {
		return r
	}
	mapped := r.Clone(context.WithValue(r.Context(), originalAPIPathKey{}, r.URL.Path))
	mapped.URL.Path = path
	if r.URL.RawPath != "" {
		mapped.URL.RawPath = canonicalAPIPath(r.URL.RawPath)
	}
	return mapped
}

func apiAliases(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, normalizeAPIRequest(r))
	})
}

// A signed peer request authenticates the path actually sent, before alias
// resolution. Sign the response over that same path for old and new peers.
func signedAPIPath(r *http.Request) string {
	if original, ok := r.Context().Value(originalAPIPathKey{}).(string); ok {
		return original
	}
	return r.URL.Path
}

func signedAPIRequest(r *http.Request) *http.Request {
	path := signedAPIPath(r)
	if path == r.URL.Path {
		return r
	}
	copy := r.Clone(r.Context())
	copy.URL.Path, copy.URL.RawPath = path, ""
	return copy
}

// Old registry consumers understand api:{schema:1,...}. Keep that projection
// only at old HTTP entrances; the canonical API and all internal state use
// api:[{version:"1.0",...}]. No installed signed manifest is rewritten.
func registryApps(r *http.Request, apps []appbus.App) interface{} {
	if !legacyAPIContext(r.Context()) {
		return apps
	}
	type legacyApp struct {
		appbus.App
		API interface{} `json:"api,omitempty"`
	}
	out := make([]legacyApp, 0, len(apps))
	for _, app := range apps {
		entry := legacyApp{App: app}
		if app.API != nil {
			raw, _ := json.Marshal(app.API.Current())
			var declaration map[string]json.RawMessage
			_ = json.Unmarshal(raw, &declaration)
			declaration["schema"] = json.RawMessage("1")
			delete(declaration, "version")
			delete(declaration, "console")
			entry.API = declaration
		}
		out = append(out, entry)
	}
	return out
}

func legacyAPIContext(ctx context.Context) bool {
	original, _ := ctx.Value(originalAPIPathKey{}).(string)
	return strings.HasPrefix(original, "/debug/") || (strings.HasPrefix(original, "/api/") && !strings.HasPrefix(original, "/api/v1.0/"))
}
