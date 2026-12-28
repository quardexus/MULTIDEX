// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// debug.go implements the optional diagnostic debug port. It is disabled by
// default (cfg.DebugPort == 0). When a port is set — in settings, applied hot —
// the server opens a separate listener on loopback by default. The debug mux
// arms host-log capture, and exposes platform diagnostics: version, health,
// logs, live SSE, providers, builtin-engine state, DOM actions, settings,
// self-update and orderly desktop shutdown.
//
// Remote connections honor the same LAN and configured bearer-token
// boundary as the main API. Direct loopback stays available to operators.
// It stays off unless a human sets a port. Log capture is released when
// the port is cleared; bounded update operation IDs remain until process exit
// so toggling the port cannot replay an already-issued update.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/hostlog"
	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/selfupdate"
)

// debugUpdater triggers a self-update from a verified manifest JSON, returning
// "" on success or an error string. Desktop, server and console hosts inject
// the same verified restart path. Embedded/test servers may leave it nil.
type debugUpdater func(manifestJSON string) string

// debugStopper asks the owning desktop host to exit through its normal
// lifecycle. The HTTP layer must never terminate the native window directly:
// it first flushes the /api/v1/debug/shutdown acknowledgement, then invokes this
// callback asynchronously.
type debugStopper func()

const (
	debugTargetHeader   = "X-Multidex-Debug-Target"
	debugIdentityHeader = "X-Multidex-Debug-Identity"
)

// SetDebugUpdater wires the host's self-update trigger for the debug port.
func (s *Server) SetDebugUpdater(fn debugUpdater) {
	s.debugMu.Lock()
	s.debugUpdater = fn
	s.debugObservedUpdater = nil
	s.debugMu.Unlock()
}

// SetDebugStopper wires the desktop host's normal shutdown signal. Server and
// console hosts intentionally leave it nil, so remote callers cannot mistake a
// closed debug listener for a stopped process.
func (s *Server) SetDebugStopper(fn debugStopper) {
	s.debugMu.Lock()
	s.debugStopper = fn
	s.debugStopSent = false
	s.debugMu.Unlock()
}

// ApplyDebugPort starts, stops or moves the debug listener to match the desired
// port (0 = off). It is safe to call repeatedly; an unchanged port and bind
// address is a no-op.
func (s *Server) ApplyDebugPort(port int) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("debug port %d is out of range", port)
	}
	s.debugMu.Lock()
	defer s.debugMu.Unlock()
	s.cfgMu.RLock()
	host := "0.0.0.0"
	// Managed test installations encode their per-install identity in the
	// long-standing app_name field. Binding those listeners to loopback here
	// avoids adding another protected-config key that older Multidex releases
	// would reject through DisallowUnknownFields.
	if s.cfg.OnlyLocalhost || s.cfg.DebugOnlyLocalhost || s.cfg.DebugIdentity() != "" {
		host = "127.0.0.1"
	}
	s.cfgMu.RUnlock()
	if s.debugPort == port && (port == 0 || s.debugListener != nil && s.debugHost == host) {
		return nil
	}
	s.stopDebugLocked()
	if port == 0 {
		return nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("open debug port %d: %w", port, err)
	}
	SetDebugLogCapture(true)
	s.debugDownloads.enable(true)
	srv := newBoundedHTTPServer(s.debugListenerHandler())
	s.debugListener = ln
	s.debugSrv = srv
	s.debugPort = port
	s.debugOpen.Store(true)
	s.debugHost = host
	s.debugStartedAt = time.Now()
	log.Printf("Diagnostic debug port opened on %s:%d — platform diagnostics, no authentication", host, port)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !isListenerClosedError(serveErr) {
			log.Printf("debug port serve stopped: %v", serveErr)
		}
	}()
	return nil
}

// stopDebugLocked tears the listener down and releases diagnostic memory. The
// caller holds debugMu.
//
// The listener closes synchronously — the port must be free before a rebind on
// the same number — while connection draining runs behind it. That ordering
// matters because the request asking to change the port is commonly served BY
// this listener: a synchronous Shutdown would wait for the very handler that
// called it, stall for the whole grace period and then force-close its own
// reply. Draining asynchronously lets that response flush normally.
func (s *Server) stopDebugLocked() {
	if s.debugListener != nil {
		_ = s.debugListener.Close()
		s.debugListener = nil
	}
	if s.debugSrv != nil {
		srv := s.debugSrv
		s.debugSrv = nil
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := srv.Shutdown(ctx); err != nil {
				_ = srv.Close()
			}
		}()
	}
	if s.debugPort != 0 {
		log.Printf("Diagnostic debug port on %s:%d closed", s.debugHost, s.debugPort)
	}
	s.debugPort = 0
	s.debugOpen.Store(false)
	s.debugHost = ""
	SetDebugLogCapture(false)
	s.debugDownloads.enable(false)
}

// stopDebug is the shutdown-path wrapper.
func (s *Server) stopDebug() {
	s.debugMu.Lock()
	s.stopDebugLocked()
	s.debugMu.Unlock()
}

func (s *Server) newDebugMux() *http.ServeMux {
	routes := http.NewServeMux()
	s.registerConversationRoutes(routes, "/api/v1/debug/agent")
	s.registerConversationRoutes(routes, "/api/v1/agent")
	routes.HandleFunc("GET /api/v1/debug/version", s.handleDebugVersion)
	routes.HandleFunc("GET /api/v1/debug/health", s.handleDebugHealth)
	routes.HandleFunc("GET /api/v1/debug/logs", s.handleDebugLogs)
	routes.HandleFunc("GET /api/v1/debug/profile", s.handleDebugProfile)
	routes.HandleFunc("GET /api/v1/debug/downloads", s.handleDebugDownloads)
	routes.HandleFunc("GET /api/v1/debug/events", s.handleSSE)
	routes.HandleFunc("GET /api/v1/debug/ui/windows", s.handleDebugUIWindows)
	routes.HandleFunc("GET /api/v1/debug/ui/actions", s.handleDebugUIActions)
	routes.HandleFunc("POST /api/v1/debug/ui/actions", s.handleDebugUICreateAction)
	routes.HandleFunc("GET /api/v1/debug/ui/actions/{id}", s.handleDebugUIGetAction)
	routes.HandleFunc("DELETE /api/v1/debug/ui/actions/{id}", s.handleDebugUICancelAction)
	routes.HandleFunc("POST /api/v1/debug/update", s.handleDebugUpdate)
	routes.HandleFunc("GET /api/v1/debug/update/status", s.handleDebugUpdateStatus)
	routes.HandleFunc("POST /api/v1/debug/shutdown", s.handleDebugShutdown)

	// Platform diagnostics reuse the exact handlers the webapp drives, so the
	// debug console and the UI cannot diverge.
	routes.HandleFunc("GET /api/v1/debug/status", s.handleStatus)
	routes.HandleFunc("GET /api/v1/debug/settings", s.handleGetSettings)
	routes.HandleFunc("PUT /api/v1/debug/settings", s.handlePutSettings)
	routes.HandleFunc("GET /api/v1/debug/modules", s.handleListModules)
	// Managed stand diagnostics reuse the shell bus contract over the identity-checked debug channel.
	routes.HandleFunc("GET /api/v1/debug/bus/registry", s.handleBusRegistry)
	routes.HandleFunc("POST /api/v1/debug/bus/call", s.handleBusCall)
	routes.HandleFunc("DELETE /api/v1/debug/modules/{name}", s.handleUninstallModule)

	// Shared provider controls retain their original contracts during the rebuild.
	registerProviderMethods(routes, map[string]http.HandlerFunc{
		"GET /api/v1/debug/agent/providers":               s.handleAgentState,
		"PUT /api/v1/debug/agent/providers":               s.handleAgentUpsertProvider,
		"GET /api/v1/debug/agent/builtin":                 s.handleAgentBuiltinStatus,
		"POST /api/v1/debug/agent/builtin/engine":         s.handleAgentBuiltinEngineStart,
		"POST /api/v1/debug/agent/builtin/engine/restart": s.handleAgentBuiltinEngineRestart,
		"POST /api/v1/debug/agent/builtin/engine/f32":     s.handleDebugAgentBuiltinF32,
		"POST /api/v1/debug/agent/builtin/engine/mode":    s.handleDebugAgentBuiltinEngineMode,
		"POST /api/v1/debug/agent/builtin/cache/evict":    s.handleAgentBuiltinCacheEvict,
		"POST /api/v1/debug/agent/builtin/download":       s.handleAgentBuiltinDownload,
		"POST /api/v1/debug/agent/builtin/unload":         s.handleAgentBuiltinUnload,
	})
	routes.HandleFunc("/api/v1/debug/agent/", handleAgentUnavailable)
	routes.HandleFunc("/api/v1/agent/", handleAgentUnavailable)
	s.registerFlowEditorRoutes(routes)
	routes.HandleFunc("GET /api/v1/events", s.handleFlowEditorEvents)
	routes.HandleFunc("/api/v1/debug/trace", handleAgentUnavailable)
	mux := http.NewServeMux()
	mux.Handle("/", apiAliases(guardDebugProcessTarget(s.guardManagedDebugTarget(guardDebugBrowserOrigin(flowEditorDebugReads(routes))))))
	return mux
}

// debugListenerHandler is what the debug port serves.
func (s *Server) debugListenerHandler() http.Handler {
	own, _ := os.Hostname()
	mux := s.newDebugMux()
	return guardDebugHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.clientNeedsAdminToken(r) {
			r = s.judgeAdminBearer(r)
			if !s.validAdminToken(r) {
				s.refuseAdmin(w, r, "Multidex debug", "administrator credentials required")
				return
			}
		}
		mux.ServeHTTP(w, r)
	}), own)
}

// guardDebugHost refuses foreign DNS names in Host, the way a DNS-rebound page arrives.
func guardDebugHost(next http.Handler, own string) http.Handler {
	own = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(own), "."))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !debugHostAllowed(r.Host, own) {
			jsonErr(w, "the debug port answers only to its IP address, localhost or this machine's name", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func debugHostAllowed(host, own string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	switch {
	case host == "":
		return false
	case net.ParseIP(host) != nil, host == "localhost", strings.HasSuffix(host, ".localhost"):
		return true
	}
	return own != "" && (host == own || host == own+".local")
}

// guardDebugBrowserOrigin prevents sandboxed module iframes or visited webpages
// from driving privileged debug listener mutations (e.g. text/plain POST to
// /api/v1/debug/bus/call, /api/v1/debug/shutdown, or /api/v1/agent/sessions)
// while keeping non-browser local CLI/orchestrator tooling and standalone
// flow-editor endpoints working.
func guardDebugBrowserOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/debug/") && strings.TrimSpace(r.Header.Get(appTokenHeader)) != "" {
			jsonErr(w, "app credentials may not access debug routes", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/") && !methodIsSafe(r.Method) {
			site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			isFlowEditorWrite := r.URL.Path == "/api/v1/agent/flow/config" || r.URL.Path == "/api/v1/agent/flow/draft"
			if site == "cross-site" || (site == "same-site" && (!isFlowEditorWrite || origin == "")) {
				jsonErr(w, "cross-origin browser requests may not mutate debug state", http.StatusForbidden)
				return
			}
			if origin != "" {
				if strings.EqualFold(origin, "null") {
					jsonErr(w, "cross-origin browser requests may not mutate debug state", http.StatusForbidden)
					return
				}
				if isFlowEditorWrite {
					if !allowFlowEditorOrigin(w, r) {
						return
					}
				} else if !requestOriginMatches(r, origin) {
					jsonErr(w, "cross-origin browser requests may not mutate debug state", http.StatusForbidden)
					return
				}
			}
			if origin == "" && requestLooksLikeBrowser(r) && site != "same-origin" {
				if ref := strings.TrimSpace(r.Referer()); ref == "" || !requestOriginMatches(r, ref) {
					jsonErr(w, "untrusted browser requests may not mutate debug state", http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// guardManagedDebugTarget keeps the legacy operator surface compatible when no
// target header is supplied, while making orchestrator-issued requests
// fail-closed against a process that merely happens to own the assigned port.
func (s *Server) guardManagedDebugTarget(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(debugTargetHeader)
		if target == "" {
			next.ServeHTTP(w, r)
			return
		}
		identity := s.cfg.DebugIdentity()
		if identity == "" || len(target) != len(identity) || subtle.ConstantTimeCompare([]byte(target), []byte(identity)) != 1 {
			jsonErr(w, "managed debug target does not match this Multidex installation", http.StatusConflict)
			return
		}
		w.Header().Set(debugIdentityHeader, identity)
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleDebugAgentBuiltinF32(w http.ResponseWriter, r *http.Request) {
	host := inference.GetBuiltinHost()
	if host == nil {
		jsonErr(w, "The hosted built-in engine is not available", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonErr(w, "invalid f32 diagnostic request: "+err.Error(), http.StatusBadRequest)
		return
	}
	host.DebugSetForceF32(req.Enabled)
	restarted, err := host.RestartEngineWindow()
	if err != nil {
		jsonErr(w, "Cannot restart the built-in engine window: "+err.Error(), http.StatusConflict)
		return
	}
	status := "starting"
	if restarted {
		status = "restarting"
	}
	jsonOK(w, map[string]interface{}{"enabled": req.Enabled, "status": status})
}

func (s *Server) handleDebugAgentBuiltinEngineMode(w http.ResponseWriter, r *http.Request) {
	host := inference.GetBuiltinHost()
	if host == nil {
		jsonErr(w, "The hosted built-in engine is not available", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		jsonErr(w, "invalid engine mode request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !host.DebugSetEngineFallbackMode(req.Mode) {
		jsonErr(w, "mode must be auto, fp16-gpu, fp32-gpu, fp32-hybrid, or auto-no-f16", http.StatusBadRequest)
		return
	}
	restarted, err := host.RestartEngineWindow()
	if err != nil {
		jsonErr(w, "Cannot restart the built-in engine window: "+err.Error(), http.StatusConflict)
		return
	}
	status := "starting"
	if restarted {
		status = "restarting"
	}
	jsonOK(w, map[string]interface{}{"mode": req.Mode, "status": status})
}

func (s *Server) handleDebugVersion(w http.ResponseWriter, r *http.Request) {
	up := s.cfg.UpdateProduct
	if up == "" {
		up = "multidex"
	}
	jsonOK(w, map[string]interface{}{
		"version":        s.cfg.Version,
		"update_product": up,
		"platform":       runtime.GOOS + "-" + runtime.GOARCH,
		"go":             runtime.Version(),
	})
}

func (s *Server) handleDebugHealth(w http.ResponseWriter, r *http.Request) {
	s.debugMu.Lock()
	startedAt := s.debugStartedAt
	port := s.debugPort
	updater := s.debugUpdater != nil
	shutdown := s.debugStopper != nil
	accepted := s.debugUpdateAccepted
	s.debugMu.Unlock()
	result := map[string]interface{}{
		"version":                s.cfg.Version,
		"platform":               runtime.GOOS + "-" + runtime.GOARCH,
		"pid":                    os.Getpid(),
		"debug_identity":         s.cfg.DebugIdentity(),
		"debug_process_identity": currentDebugProcessIdentity,
		"debug_port":             port,
		"uptime":                 time.Since(startedAt).Round(time.Second).String(),
		"trace_active":           false,
		"agent_available":        s.conversations != nil,
		"self_update":            updater,
		"shutdown":               shutdown,
		"time":                   time.Now().Format(time.RFC3339),
	}
	if accepted != nil {
		result["update_accepted"] = accepted()
	}
	jsonOK(w, result)
}

const debugShutdownDelay = 100 * time.Millisecond

// handleDebugShutdown acknowledges the request before asking the desktop host
// to leave. Invoking the callback synchronously would let WebView termination
// tear down this listener while its own response was still being written.
func (s *Server) handleDebugShutdown(w http.ResponseWriter, r *http.Request) {
	s.debugMu.Lock()
	stopper := s.debugStopper
	alreadyScheduled := s.debugStopSent
	if stopper != nil && !alreadyScheduled {
		s.debugStopSent = true
	}
	s.debugMu.Unlock()
	if stopper == nil {
		jsonErr(w, "this run mode cannot shut down through the debug port (no desktop lifecycle callback)", http.StatusConflict)
		return
	}

	jsonStatus(w, http.StatusAccepted, map[string]interface{}{
		"accepted":          true,
		"already_scheduled": alreadyScheduled,
		"note":              "the desktop host is shutting down; wait for /api/v1/debug/health to become unavailable",
	})
	_ = http.NewResponseController(w).Flush()
	if alreadyScheduled {
		return
	}
	go func() {
		timer := time.NewTimer(debugShutdownDelay)
		defer timer.Stop()
		<-timer.C
		stopper()
	}()
}

func (s *Server) handleDebugLogs(w http.ResponseWriter, r *http.Request) {
	limit := debugQueryInt(r, "limit", 500)
	jsonOK(w, map[string]interface{}{"lines": DebugLogTail(limit)})
}

// handleDebugUpdate checks the update channel for a newer release and, if one
// exists, triggers the host's verified self-update — the same signature-checked
// path the update button drives, never a raw download. The response reports
// what it found; on a successful trigger the process stages the update and
// restarts, so the caller should re-probe /api/v1/debug/version after the app returns.
// The port comes back with it: it lives in the persisted settings.
func (s *Server) handleDebugUpdate(w http.ResponseWriter, r *http.Request) {
	if s.handleTrackedDebugUpdate(w, r) {
		return
	}
	s.debugMu.Lock()
	updater := s.debugUpdater
	s.debugMu.Unlock()
	if updater == nil {
		jsonErr(w, "this run mode cannot self-update (no desktop restart path); update the process externally", http.StatusConflict)
		return
	}
	product := s.cfg.UpdateProduct
	if product == "" {
		product = "multidex"
	}
	platform := runtime.GOOS + "-" + runtime.GOARCH
	local := s.cfg.Version

	manifest, raw, err := fetchHostUpdateManifest(r.Context(), product, platform, local, s.selfUpdatePackageKind())
	if err != nil {
		jsonErr(w, "check update channel: "+err.Error(), http.StatusBadGateway)
		return
	}
	if manifest == nil {
		jsonOK(w, map[string]interface{}{"updated": false, "current": local, "reason": "already up to date"})
		return
	}
	if trigErr := updater(string(raw)); trigErr != "" {
		jsonErr(w, "start update: "+trigErr, http.StatusInternalServerError)
		return
	}
	log.Printf("Debug port triggered self-update %s -> %s", local, manifest.Version)
	jsonOK(w, map[string]interface{}{
		"updated": true, "from": local, "to": manifest.Version,
		"note": "update accepted; download is asynchronous. Re-probe /api/v1/debug/version after restart.",
	})
}

// fetchUpdateManifest asks the public update server for the newest release for
// this product/platform relative to the running version. It returns (nil, nil,
// nil) when the channel reports no newer build (HTTP 204). The raw bytes are
// forwarded verbatim to the verified updater, which re-checks the signature.
func fetchUpdateManifest(ctx context.Context, product, platform, localVersion string) (*selfupdate.Manifest, []byte, error) {
	ver := localVersion
	if ver == "" {
		ver = "0.0.0"
	}
	url := fmt.Sprintf("https://update.quardexus.com/%s/%s/%s", product, platform, ver)
	return fetchUpdateManifestAt(ctx, url, true)
}

// A channel may answer 204 and retains its existing redirect behavior. An exact
// package sidecar must answer with metadata at that URL, as the GUI requires.
func fetchUpdateManifestAt(ctx context.Context, url string, channel bool) (*selfupdate.Manifest, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, err
	}
	client := *http.DefaultClient
	if !channel {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if channel && resp.StatusCode == http.StatusNoContent {
		return nil, nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !channel && resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("update server returned HTTP %d", resp.StatusCode)
	}
	const maxManifestBytes = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > maxManifestBytes {
		return nil, nil, fmt.Errorf("update manifest is unreasonably large")
	}
	var manifest selfupdate.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, nil, fmt.Errorf("decode manifest: %w", err)
	}
	return &manifest, raw, nil
}

func debugQueryInt(r *http.Request, key string, fallback int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

// hostLogPath is the on-disk host log the debug port also reads a tail of.
func hostLogPath() string {
	// Prepare pins this root before the host opens its log. Installed .app/deb
	// packages keep multistor in user storage, away from the executable; use
	// that same installation boundary without preparing or creating anything.
	if securityRoot := strings.TrimSpace(os.Getenv(securematerial.RootDirectoryEnv)); filepath.IsAbs(securityRoot) {
		return filepath.Join(filepath.Dir(filepath.Clean(securityRoot)), "runtime", "logs", "multidex-app.log")
	}
	return filepath.Join(executableDir(), "multistor", "runtime", "logs", "multidex-app.log")
}

// readHostLogTail returns up to limit trailing lines of the on-disk host log —
// a fallback for lines written before the debug port armed the in-RAM capture.
func readHostLogTail(limit int) []string {
	path := hostLogPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := splitLogLines(string(data))
	// Right after a rotation the current file is short; the rest of the
	// tail is in the newest rotated copy.
	if limit > 0 && len(lines) < limit {
		if older, err := os.ReadFile(hostlog.GenerationPath(path, 1)); err == nil {
			lines = append(splitLogLines(string(older)), lines...)
		}
	}
	if limit > 0 && len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}
