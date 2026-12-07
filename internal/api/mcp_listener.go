// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// ApplyMCPPort controls only the explicit, loopback-only MCP transport.
// Rebinding is transactional: a busy new port leaves the previous listener and
// its sessions intact. Disabling closes connections and revokes MCP sessions.
func (s *Server) ApplyMCPPort(port int) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("MCP port %d is out of range", port)
	}
	s.mcpListenerMu.Lock()
	defer s.mcpListenerMu.Unlock()
	if port == s.mcpPort && (port == 0 || s.mcpListener != nil) {
		return nil
	}
	if port == 0 {
		s.stopMCPLocked()
		return nil
	}
	s.cfgMu.RLock()
	enabled := s.cfg != nil && s.cfg.MCPEnabled()
	s.cfgMu.RUnlock()
	if !enabled || s.appBus == nil {
		return fmt.Errorf("MCP requires enabled MCP and application bus features")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("open MCP port %d: %w", port, err)
	}
	s.stopMCPLocked()
	srv := newBoundedHTTPServer(s.newMCPListenerHandler())
	s.mcpListener, s.mcpHTTPServer, s.mcpPort = ln, srv, port
	log.Printf("MCP listener opened on 127.0.0.1:%d", port)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !isListenerClosedError(serveErr) {
			log.Printf("MCP listener stopped: %v", serveErr)
		}
	}()
	return nil
}

func (s *Server) stopMCPLocked() {
	if s.mcpListener != nil {
		_ = s.mcpListener.Close()
		s.mcpListener = nil
	}
	if s.mcpHTTPServer != nil {
		_ = s.mcpHTTPServer.Close()
		s.mcpHTTPServer = nil
	}
	if s.mcpPort != 0 {
		log.Printf("MCP listener on 127.0.0.1:%d closed", s.mcpPort)
	}
	s.mcpPort = 0
	s.closeMCPSessions()
}

func (s *Server) stopMCP() {
	s.mcpListenerMu.Lock()
	s.stopMCPLocked()
	s.mcpListenerMu.Unlock()
}

func (s *Server) newMCPListenerHandler() http.Handler {
	mux := http.NewServeMux()
	// The bare port is a direct protocol alias, not an HTTP redirect. Exact
	// root matching preserves unknown-route 404s and POST/SSE session behavior.
	for _, path := range []string{"/{$}", "/api/v1/mcp", "/mcp"} {
		mux.HandleFunc("POST "+path, s.handleMCPPost)
		mux.HandleFunc("GET "+path, s.handleMCPGet)
		mux.HandleFunc("DELETE "+path, s.handleMCPDelete)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Do not let a module frame or untrusted browser acquire host-level MCP capabilities,
		// regardless of whether it hits /, /mcp, or /api/v1/mcp.
		if status, reason := s.appScopeVerdict(r); status != 0 {
			jsonErr(w, reason, status)
			return
		}
		if requestFromUntrustedBrowser(r) {
			jsonErr(w, "untrusted browser documents may not access MCP", http.StatusForbidden)
			return
		}
		if !validMCPOrigin(r) {
			http.Error(w, "invalid Origin", http.StatusForbidden)
			return
		}
		// Loopback is local-user access only with a local Host and no forwarding.
		// Deliberately do not inherit anonymous LAN mode or ambient cookie auth.
		if !requestTrustedLocal(r) && !s.validAdminToken(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="multidex-mcp"`)
			jsonErr(w, "MCP requires a direct local connection or an admin Bearer token", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func parseMCPPortValue(raw interface{}) (int, error) {
	var port int
	switch v := raw.(type) {
	case nil:
		return 0, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) || v < 0 || v > 65535 {
			return 0, fmt.Errorf("mcp_port must be a whole number between 0 and 65535")
		}
		port = int(v)
	case string:
		v = strings.TrimSpace(v)
		if v == "" {
			return 0, nil
		}
		for _, c := range v {
			if c < '0' || c > '9' {
				return 0, fmt.Errorf("mcp_port must contain decimal digits only")
			}
		}
		var err error
		port, err = strconv.Atoi(v)
		if err != nil {
			return 0, fmt.Errorf("mcp_port must be a whole number between 0 and 65535")
		}
	default:
		return 0, fmt.Errorf("mcp_port must be a number")
	}
	if port < 0 || port > 65535 {
		return 0, fmt.Errorf("mcp_port must be between 0 and 65535")
	}
	return port, nil
}
