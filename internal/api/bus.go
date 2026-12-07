// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/appbus"
)

func (s *Server) setupBusRoutes() {
	s.mux.HandleFunc("GET /api/v1/bus/permissions", s.handleBusPermissions)
	s.mux.HandleFunc("POST /api/v1/bus/permissions/batch", s.handleBusPermissionBatch)
	s.mux.HandleFunc("POST /api/v1/p2p/bus/call", s.handlePeerBusCall)
	s.mux.HandleFunc("POST /api/v1/p2p/bus/registry", s.handlePeerBusRegistry)
	s.mux.HandleFunc("GET /api/v1/p2p/exports/{fingerprint}", s.handlePeerExports)
	s.mux.HandleFunc("PUT /api/v1/p2p/exports/{fingerprint}", s.handlePeerExportUpdate)
	s.mux.HandleFunc("GET /api/v1/bus/registry", s.handleBusRegistry)
	s.mux.HandleFunc("POST /api/v1/bus/call", s.handleBusCall)
	s.mux.HandleFunc("POST /api/v1/bus/emit", s.handleBusEmit)
	s.mux.HandleFunc("POST /api/v1/bus/ready", s.handleBusReady)
	s.mux.HandleFunc("DELETE /api/v1/bus/ready", s.handleBusReady)
	s.mux.HandleFunc("GET /api/v1/bus/inbox", s.handleBusInbox)
	s.mux.HandleFunc("POST /api/v1/bus/inbox/ack", s.handleBusInboxAck)
	s.mux.HandleFunc("POST /api/v1/bus/results/{id}", s.handleBusResult)
	s.mux.HandleFunc("GET /api/v1/bus/stream", s.handleBusStream)
	s.mux.HandleFunc("GET /api/v1/bus/journal", s.handleBusJournal)
	s.mux.HandleFunc("GET /api/v1/bus/grants", s.handleBusGrants)
	s.mux.HandleFunc("PUT /api/v1/bus/grants", s.handleBusPutGrant)
	s.mux.HandleFunc("GET /api/v1/bus/consents", s.handleBusConsents)
	s.mux.HandleFunc("PUT /api/v1/bus/consents", s.handleBusPutConsent)
	s.mux.HandleFunc("GET /api/v1/bus/seed", s.handleBusSeed)
	s.mux.HandleFunc("GET /api/v1/bus/approvals", s.handleBusApprovals)
	s.mux.HandleFunc("POST /api/v1/bus/approvals/{id}", s.handleBusApprovalDecision)
}

func (s *Server) handleBusRegistry(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	caller, ok := s.optionalAppPrincipal(r)
	if !ok {
		jsonErr(w, "invalid or expired app token", http.StatusUnauthorized)
		return
	}
	if s.appRegistry == nil {
		jsonOK(w, map[string]interface{}{"revision": 0, "apps": []appbus.App{}})
		return
	}
	apps := s.appRegistry.List()
	if caller != "" {
		filtered := make([]appbus.App, 0, len(apps))
		for _, entry := range apps {
			if entry.Name == caller || s.appRegistry.AllowedByDeclaration(caller, entry.Name, "*") || appVisibleToCaller(s.appRegistry, caller, entry) {
				filtered = append(filtered, entry)
			}
		}
		apps = filtered
	}
	if rawToken != "" && !s.revalidateAppCredential(r, rawToken, caller) {
		jsonErr(w, "app token expired while preparing registry", http.StatusUnauthorized)
		return
	}
	jsonOK(w, map[string]interface{}{"revision": s.appRegistry.Revision(), "apps": registryApps(r, apps)})
}

func (s *Server) handleBusCall(w http.ResponseWriter, r *http.Request) {
	if s.appBus == nil {
		jsonErr(w, "app bus is disabled", http.StatusNotFound)
		return
	}
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	app, ok := s.optionalAppPrincipal(r)
	if !ok {
		jsonErr(w, "invalid or expired app token", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, appbus.MaxArgsBytes+4096)
	var request appbus.CallRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		jsonErr(w, "invalid bus call: "+err.Error(), http.StatusBadRequest)
		return
	}
	principal := "ui:shell"
	if app != "" {
		if !s.revalidateAppCredential(r, rawToken, app) {
			jsonErr(w, "app token expired while reading the request", http.StatusUnauthorized)
			return
		}
		principal = "app:" + app
	}
	jsonOK(w, s.appBus.Call(r.Context(), principal, request))
}

// optionalAppPrincipal resolves the credential exactly once, before handlers
// block on attacker-controlled bodies. A present token may never silently
// downgrade to ambient ui:shell authority after expiry or frame revocation.
func (s *Server) optionalAppPrincipal(r *http.Request) (string, bool) {
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	if token == "" {
		return "", true
	}
	app := s.credentialAppForRequest(r)
	return app, app != ""
}

func (s *Server) revalidateAppCredential(r *http.Request, rawToken, expectedApp string) bool {
	if rawToken == "" || expectedApp == "" || strings.TrimSpace(r.Header.Get(appTokenHeader)) != rawToken {
		return false
	}
	return s.credentialAppForRequest(r) == expectedApp
}

// setFrameReadyForCredential keeps the final readiness write in the same
// critical section as frame mint/revoke. Without that last check, an old POST
// can validate, lose its generation, and overwrite the replacement's ready set.
func (s *Server) setFrameReadyForCredential(r *http.Request, rawToken, app string, tools []string) bool {
	if !s.revalidateAppCredential(r, rawToken, app) {
		return false
	}
	session := frameSessionID(rawToken)
	if session == "" {
		// Stable native-process credentials have no frame generation and retain
		// their existing registry behavior.
		s.appRegistry.SetFrameReadySession(app, "", tools)
		return true
	}
	if s.frameMutationAfterCredentialCheck != nil {
		s.frameMutationAfterCredentialCheck()
	}
	return s.commitCurrentFrameToken(rawToken, app, func(currentSession string, validUntil time.Time) {
		if s.multipleFrameWindowsLocked(app) {
			s.appRegistry.AddFrameReadySessionUntil(app, currentSession, tools, validUntil)
			return
		}
		s.appRegistry.SetFrameReadySessionUntil(app, currentSession, tools, validUntil)
	})
}

func (s *Server) handleBusEmit(w http.ResponseWriter, r *http.Request) {
	if s.appBus == nil {
		jsonErr(w, "app bus is disabled", http.StatusNotFound)
		return
	}
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	app := s.credentialAppForRequest(r)
	if app == "" {
		jsonErr(w, "app token required", http.StatusUnauthorized)
		return
	}
	var body struct {
		Event   string      `json:"event"`
		Payload interface{} `json:"payload"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, appbus.MaxEventBytes+1024)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.revalidateAppCredential(r, rawToken, app) {
		jsonErr(w, "app token expired while reading the request", http.StatusUnauthorized)
		return
	}
	if callErr := s.appBus.Emit("app:"+app, body.Event, body.Payload); callErr != nil {
		jsonOK(w, map[string]interface{}{"ok": false, "error": callErr})
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleBusReady(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	app := s.credentialAppForRequest(r)
	if app == "" {
		jsonErr(w, "app token required", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodDelete {
		if !s.revalidateAppCredential(r, rawToken, app) {
			jsonErr(w, "app token expired", http.StatusUnauthorized)
			return
		}
		s.appRegistry.ClearFrameReadySession(app, frameSessionID(rawToken))
		if s.appBus != nil {
			s.appBus.Inbox().Wake(app)
		}
		jsonOK(w, map[string]interface{}{"ok": true})
		return
	}
	var body struct {
		Tools []string `json:"tools"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.setFrameReadyForCredential(r, rawToken, app, body.Tools) {
		jsonErr(w, "app token expired while reading the request", http.StatusUnauthorized)
		return
	}
	if s.appBus != nil {
		s.appBus.Inbox().Wake(app)
	}
	jsonOK(w, map[string]interface{}{"ok": true, "revision": s.appRegistry.Revision()})
}

func (s *Server) handleBusInbox(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	app := s.credentialAppForRequest(r)
	if app == "" || s.appBus == nil {
		jsonErr(w, "app token required", http.StatusUnauthorized)
		return
	}
	since, _ := strconv.ParseUint(r.URL.Query().Get("since"), 10, 64)
	wait := 25 * time.Second
	if raw := strings.TrimSpace(r.URL.Query().Get("wait")); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed >= 0 && parsed <= 25*time.Second {
			wait = parsed
		}
	}
	// Always bound the poll: wait=0s asks for what is queued now. Skipping the
	// deadline for zero made it the one value that waited without any limit.
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	var items []appbus.InboxItem
	var cursor uint64
	// Bind every frame delivery to its exact document, also in single-owner
	// mode. Changing the window policy must not make a claimed call free again.
	if session := frameSessionID(rawToken); session != "" {
		items, cursor = s.appBus.Inbox().PollSession(ctx, app, session, since, func(other string) bool {
			return s.frameSessionLive(app, other)
		}, func() map[string]bool {
			return s.appRegistry.FrameSessionTools(app, session)
		}, func(claim func()) bool {
			if s.frameMutationAfterCredentialCheck != nil {
				s.frameMutationAfterCredentialCheck()
			}
			// Authentication before a long poll is not sufficient: its bearer
			// may be revoked while waiting. Commit the claim under frameMu so a
			// retired poll cannot steal fresh work before the final HTTP check.
			return s.commitCurrentFrameToken(rawToken, app, func(_ string, _ time.Time) { claim() })
		})
	} else {
		items, cursor = s.appBus.Inbox().Poll(ctx, app, since)
	}
	if !s.revalidateAppCredential(r, rawToken, app) {
		jsonErr(w, "app token expired while waiting for inbox", http.StatusUnauthorized)
		return
	}
	jsonOK(w, map[string]interface{}{"cursor": cursor, "items": items})
}

func (s *Server) handleBusInboxAck(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	app := s.credentialAppForRequest(r)
	if app == "" || s.appBus == nil {
		jsonErr(w, "app token required", http.StatusUnauthorized)
		return
	}
	var body struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.revalidateAppCredential(r, rawToken, app) {
		jsonErr(w, "app token expired while reading the request", http.StatusUnauthorized)
		return
	}
	if !s.appBus.Inbox().AckSession(app, frameSessionID(rawToken), body.RequestID) {
		jsonErr(w, "request not found", http.StatusNotFound)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleBusResult(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	app := s.credentialAppForRequest(r)
	if app == "" || s.appBus == nil {
		jsonErr(w, "app token required", http.StatusUnauthorized)
		return
	}
	var response appbus.CallResponse
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, appbus.MaxResultBytes+1024)).Decode(&response); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.revalidateAppCredential(r, rawToken, app) {
		jsonErr(w, "app token expired while reading the request", http.StatusUnauthorized)
		return
	}
	response.CallID = ""
	response.ElapsedMS = 0
	if response.Error != nil {
		response.Error.Code = "tool_error"
		response.Error.Retryable = false
		response.Error.SchemaPath = ""
		response.Error.Hint = ""
		response.Error.Message = strings.TrimSpace(response.Error.Message)
		if runes := []rune(response.Error.Message); len(runes) > 512 {
			response.Error.Message = string(runes[:512])
		}
		response.OK = false
	}
	if !s.appBus.Inbox().CompleteSession(app, frameSessionID(rawToken), r.PathValue("id"), response) {
		jsonErr(w, "request not found or belongs to another app", http.StatusNotFound)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true})
}

// handleBusStream is the personal application event stream: SSE `bus_event`
// frames for every event the app subscribed to (?events=<patterns>) and may
// see. Notification grade by contract — the inbox long-poll stays the
// authoritative delivery channel; here a slow reader loses oldest events and
// is told so in a `: dropped N` comment. The stream has NO server-side
// duration limit: it lives until the client goes away, and the periodic
// keepalive comments are writes, not deadlines.
func (s *Server) handleBusStream(w http.ResponseWriter, r *http.Request) {
	rawToken := strings.TrimSpace(r.Header.Get(appTokenHeader))
	app := s.credentialAppForRequest(r)
	if app == "" {
		jsonErr(w, "app token required", http.StatusUnauthorized)
		return
	}
	if s.appBus == nil {
		jsonErr(w, "app bus is disabled", http.StatusNotFound)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		jsonErr(w, "streaming is not supported on this connection", http.StatusInternalServerError)
		return
	}
	patterns, err := parseEventPatterns(r.URL.Query().Get("events"))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	subscription := s.appBus.Events().Subscribe(app, patterns)
	defer subscription.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	if !s.revalidateAppCredential(r, rawToken, app) {
		jsonErr(w, "app token expired", http.StatusUnauthorized)
		return
	}
	if _, err := io.WriteString(w, "retry: 3000\n: qbox app event stream\n\n"); err != nil {
		return
	}
	flusher.Flush()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	credentialCheck := time.NewTicker(time.Second)
	defer credentialCheck.Stop()
	ctx := r.Context()
	for {
		if !s.revalidateAppCredential(r, rawToken, app) {
			return
		}
		events, dropped := subscription.Drain()
		// Revocation can race the first check above while Drain is becoming
		// runnable. Revalidate the exact frame generation again after taking the
		// queue and before writing any of its contents to the old connection.
		if !s.revalidateAppCredential(r, rawToken, app) {
			return
		}
		if dropped > 0 {
			if _, err := fmt.Fprintf(w, ": dropped %d\n\n", dropped); err != nil {
				return
			}
		}
		for _, event := range events {
			data, err := json.Marshal(event)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: bus_event\ndata: %s\n\n", data); err != nil {
				return
			}
		}
		if len(events) > 0 || dropped > 0 {
			flusher.Flush()
		}
		select {
		case <-ctx.Done():
			return
		case <-subscription.Wake():
		case <-credentialCheck.C:
		case <-keepalive.C:
			if !s.revalidateAppCredential(r, rawToken, app) {
				return
			}
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// parseEventPatterns turns the ?events= query value into a validated pattern
// list; an empty value subscribes to everything the caller may see.
func parseEventPatterns(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{"*"}, nil
	}
	parts := strings.Split(raw, ",")
	patterns := make([]string, 0, len(parts))
	for _, part := range parts {
		pattern := strings.TrimSpace(part)
		if pattern == "" {
			continue
		}
		if !appbus.ValidEventPattern(pattern) {
			return nil, fmt.Errorf("invalid event pattern %q (use *, app.* or app.event)", pattern)
		}
		patterns = append(patterns, pattern)
	}
	if len(patterns) == 0 {
		return []string{"*"}, nil
	}
	return patterns, nil
}

func (s *Server) handleBusJournal(w http.ResponseWriter, r *http.Request) {
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	jsonOK(w, map[string]interface{}{"entries": s.appBus.Journal().Tail(tail)})
}

func (s *Server) handleBusGrants(w http.ResponseWriter, _ *http.Request) {
	jsonOK(w, map[string]interface{}{"grants": s.appBus.Grants().List()})
}

func (s *Server) handleBusPutGrant(w http.ResponseWriter, r *http.Request) {
	if s.appBus == nil {
		jsonErr(w, "app bus is disabled", http.StatusNotFound)
		return
	}
	var body struct {
		appbus.Grant
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Principal == "" || body.App == "" || body.Tool == "" {
		jsonErr(w, "principal, app and tool are required", http.StatusBadRequest)
		return
	}
	if body.Allowed && strings.HasPrefix(body.App, "providers:") {
		if _, _, available := s.currentProviderGrant(body.Grant); !available {
			jsonErr(w, "provider permission no longer matches a current caller and provider configuration", http.StatusConflict)
			return
		}
	}
	setGrant := func() error {
		if body.RequestID != "" {
			return s.appBus.DecideGrantRequest(body.RequestID, body.Principal, body.App, body.Tool, body.Allowed)
		}
		return s.appBus.SetGrant(body.Principal, body.App, body.Tool, body.Allowed)
	}
	var err error
	if fingerprint, peerPrincipal := peerGrantFingerprint(body.Principal); peerPrincipal {
		if s.peers == nil {
			jsonErr(w, "peer is not paired", http.StatusNotFound)
			return
		}
		var paired bool
		paired, err = s.peers.withPaired(fingerprint, setGrant)
		if !paired {
			jsonErr(w, "peer is not paired", http.StatusNotFound)
			return
		}
	} else {
		err = setGrant()
	}
	if err != nil {
		status := http.StatusInternalServerError
		if body.RequestID != "" {
			status = http.StatusConflict
		}
		jsonErr(w, err.Error(), status)
		return
	}
	s.publishBusGrantChanged(map[string]interface{}{
		"principal": body.Principal, "app": body.App, "tool": body.Tool, "allowed": body.Allowed,
	})
	jsonOK(w, map[string]interface{}{"ok": true})
}

func peerGrantFingerprint(principal string) (string, bool) {
	if !strings.HasPrefix(principal, "peer:") {
		return "", false
	}
	fingerprint := strings.TrimPrefix(principal, "peer:")
	if cut := strings.IndexByte(fingerprint, '/'); cut >= 0 {
		fingerprint = fingerprint[:cut]
	}
	return fingerprint, true
}

func (s *Server) publishBusGrantChanged(payload map[string]interface{}) {
	if s.bus != nil {
		s.bus.Publish("bus_grant_changed", payload)
	}
}

func (s *Server) handleBusConsents(w http.ResponseWriter, r *http.Request) {
	jsonOK(w, map[string]interface{}{
		"policy_mode": s.appBus.PolicyMode(),
		"consents":    s.appBus.ConsentViews(strings.TrimSpace(r.URL.Query().Get("app"))),
	})
}

func (s *Server) handleBusPutConsent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Caller string `json:"caller"`
		App    string `json:"app"`
		Tool   string `json:"tool"`
		Allow  bool   `json:"allow"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.appBus.DecideConsent(body.Caller, body.App, body.Tool, body.Allow); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true})
}

func (s *Server) handleBusSeed(w http.ResponseWriter, _ *http.Request) {
	jsonOK(w, map[string]interface{}{
		"policy_mode": s.appBus.PolicyMode(),
		"observed":    s.appBus.SeedViews(),
	})
}

func (s *Server) handleBusApprovals(w http.ResponseWriter, _ *http.Request) {
	jsonOK(w, map[string]interface{}{"plans": s.appBus.PendingPlans()})
}

func (s *Server) handleBusApprovalDecision(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Allow bool `json:"allow"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.appBus.DecidePlan(r.PathValue("id"), body.Allow); err != nil {
		jsonErr(w, err.Error(), http.StatusNotFound)
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true})
}

func appVisibleToCaller(registry *appbus.Registry, caller string, entry appbus.App) bool {
	if entry.API == nil {
		return false
	}
	for _, tool := range entry.API.Tools {
		if registry.AllowedByDeclaration(caller, entry.Name, tool.Name) {
			return true
		}
	}
	for _, skill := range entry.API.Skills {
		if registry.AllowedByDeclaration(caller, entry.Name, skill.Name) {
			return true
		}
	}
	return false
}
