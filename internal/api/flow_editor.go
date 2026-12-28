// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"net/http"
	"net/url"
	"os"
	"strings"

	floweditor "github.com/quardexus/multidex/flow-editor"
)

func allowFlowEditorOrigin(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	allowed := origin == "" || requestOriginMatches(r, origin)
	// A separate development editor must be pinned to its exact origin,
	// including scheme and port. Other loopback pages have no implicit grant.
	if !allowed && origin == strings.TrimSpace(os.Getenv("MULTIDEX_FLOW_EDITOR_ORIGIN")) {
		parsed, err := url.Parse(origin)
		if err == nil && parsed.Port() != "" && parsed.User == nil && parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == "" && (parsed.Scheme == "http" || parsed.Scheme == "https") {
			switch parsed.Hostname() {
			case "localhost", "127.0.0.1", "::1":
				allowed = true
			}
		}
	}
	if !allowed {
		jsonErr(w, "origin is not allowed to access the flow editor", http.StatusForbidden)
		return false
	}
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Add("Vary", "Origin")
	}
	return true
}

func (s *Server) handleFlowEditorOptions(w http.ResponseWriter, r *http.Request) {
	if !allowFlowEditorOrigin(w, r) {
		return
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, PUT, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Set("Access-Control-Max-Age", "600")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleFlowEditorEvents(w http.ResponseWriter, r *http.Request) {
	// The debug alias is an observer, never a trusted UI action executor.
	// Reuse the existing /api/v1/debug/events rule that rejects window_id admission.
	observer := r.Clone(r.Context())
	address := *r.URL
	address.Path = "/api/v1/debug/events"
	observer.URL = &address
	s.handleSSE(w, observer)
}

func (s *Server) registerFlowEditorRoutes(mux *http.ServeMux) {
	for _, path := range []string{"/flow-editor", "/flow-editor/"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", "GET, HEAD")
			jsonErr(w, "method not allowed", http.StatusMethodNotAllowed)
		})
	}
	mux.HandleFunc("GET /flow-editor", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/flow-editor/", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /flow-editor/", func(w http.ResponseWriter, r *http.Request) {
		if !allowFlowEditorOrigin(w, r) {
			return
		}
		var raw []byte
		mime := "application/json; charset=utf-8"
		switch r.URL.Path {
		case "/flow-editor/", "/flow-editor/index.html":
			raw, mime = floweditor.IndexHTML, "text/html; charset=utf-8"
			setShellDocumentSecurityHeaders(w)
		case "/flow-editor/flow.default.json":
			raw = floweditor.DefaultFlow
		case "/flow-editor/node-contracts.json":
			raw = floweditor.NodeContracts
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(raw)
	})
}

// The existing debug listener is the standalone editor connection surface.
// Its read-only run inspection aliases retain the editor's restricted CORS;
// mutations and the normal appscope retain their existing authority checks.
func flowEditorDebugReads(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/agent/sessions/"), "/")
		ownedRunRead := strings.HasPrefix(r.URL.Path, "/api/v1/agent/sessions/") && (len(parts) == 1 || (len(parts) == 2 || len(parts) == 3) && parts[1] == "jobs")
		if r.Method == http.MethodGet && (r.URL.Path == "/api/v1/events" || r.URL.Path == "/api/v1/agent/sessions" || ownedRunRead) {
			if !allowFlowEditorOrigin(w, r) {
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
