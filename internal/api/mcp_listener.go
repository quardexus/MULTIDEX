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

// ApplyMCPPort controls the optional dedicated MCP development listener.
// It binds 127.0.0.1 when OnlyLocalhost is enabled (or on managed test
// installations) and 0.0.0.0 otherwise. Rebinding is transactional when moving
// to a different port: a busy new port leaves the previous listener and its
// sessions intact. Disabling closes connections and revokes MCP sessions.
func (s *Server) ApplyMCPPort(port int) error {
	return s.applyMCPPort(port, net.Listen)
}

func (s *Server) applyMCPPort(port int, listen func(string, string) (net.Listener, error)) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("MCP port %d is out of range", port)
	}
	s.mcpListenerMu.Lock()
	defer s.mcpListenerMu.Unlock()
	s.cfgMu.RLock()
	enabled := s.cfg != nil && s.cfg.MCPEnabled()
	host := "127.0.0.1"
	if s.cfg != nil && !s.cfg.OnlyLocalhost && s.cfg.DebugIdentity() == "" {
		host = "0.0.0.0"
	}
	s.cfgMu.RUnlock()
	if port == s.mcpPort && (port == 0 || s.mcpListener != nil && s.mcpHost == host) {
		return nil
	}
	if port == 0 {
		s.stopMCPLocked()
		return nil
	}
	if !enabled || s.appBus == nil {
		return fmt.Errorf("MCP requires enabled MCP and application bus features")
	}
	var ln net.Listener
	var err error
	if port == s.mcpPort && s.mcpListener != nil && s.mcpHost != host {
		// Same port across overlapping addresses (127.0.0.1 <-> 0.0.0.0) on Windows:
		// release the old acceptor first and best-effort restore it on failure.
		prevHost := s.mcpHost
		// A refused move can restore the original endpoint. Close its
		// transports now, but only revoke sessions once the outcome is known.
		s.closeMCPListenerLocked()
		ln, err = listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			if restoreLn, restoreErr := listen("tcp", net.JoinHostPort(prevHost, strconv.Itoa(port))); restoreErr == nil {
				restoreSrv := newBoundedHTTPServer(s.newMCPListenerHandler())
				s.mcpListener, s.mcpHTTPServer, s.mcpPort, s.mcpHost = restoreLn, restoreSrv, port, prevHost
				go func() {
					if serveErr := restoreSrv.Serve(restoreLn); serveErr != nil && !isListenerClosedError(serveErr) {
						log.Printf("MCP listener stopped: %v", serveErr)
					}
				}()
			} else {
				s.closeMCPSessions()
				return fmt.Errorf("open MCP port %d on %s: %w; restore %s: %w", port, host, err, prevHost, restoreErr)
			}
			return fmt.Errorf("open MCP port %d on %s: %w", port, host, err)
		}
		s.closeMCPSessions()
	} else {
		ln, err = listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return fmt.Errorf("open MCP port %d: %w", port, err)
		}
		s.stopMCPLocked()
	}
	srv := newBoundedHTTPServer(s.newMCPListenerHandler())
	s.mcpListener, s.mcpHTTPServer, s.mcpPort, s.mcpHost = ln, srv, port, host
	log.Printf("MCP listener opened on %s:%d", host, port)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !isListenerClosedError(serveErr) {
			log.Printf("MCP listener stopped: %v", serveErr)
		}
	}()
	return nil
}

func (s *Server) stopMCPLocked() {
	s.closeMCPListenerLocked()
	s.closeMCPSessions()
}

func (s *Server) closeMCPListenerLocked() {
	if s.mcpListener != nil {
		_ = s.mcpListener.Close()
		s.mcpListener = nil
	}
	if s.mcpHTTPServer != nil {
		_ = s.mcpHTTPServer.Close()
		s.mcpHTTPServer = nil
	}
	if s.mcpPort != 0 {
		host := s.mcpHost
		if host == "" {
			host = "127.0.0.1"
		}
		log.Printf("MCP listener on %s:%d closed", host, s.mcpPort)
	}
	s.mcpPort = 0
	s.mcpHost = ""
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
		// Follow the global OnlyLocalhost / admin-token policy without accepting
		// ambient cookie auth or relayed/DNS-rebinding requests.
		if r = s.judgeAdminBearer(r); s.clientNeedsAdminToken(r) && !s.validAdminToken(r) {
			s.refuseAdmin(w, r, "multidex-mcp", "MCP requires a direct local connection or an admin Bearer token")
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
