// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// sse.go contains the Server-Sent Events endpoint and the background poller
// that publishes module status changes onto the event bus.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type observedModuleStatus struct {
	status    string
	port      int
	startTime string
}

type pendingModuleEvent struct {
	name    string
	payload map[string]interface{}
}

// pollModuleStatus emits SSE events whenever a module's status changes; it
// stops when the server shuts down.
func (s *Server) pollModuleStatus() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.pollDone:
			return
		case <-ticker.C:
		}
		s.publishModuleEvents(s.reconcileModuleStatuses(s.listModuleStatuses()))
	}
}

func (s *Server) listModuleStatuses() map[string]observedModuleStatus {
	modules := s.dexus.ListModules()
	current := make(map[string]observedModuleStatus, len(modules))
	for _, module := range modules {
		startTime := ""
		if module.StartTime != nil {
			startTime = module.StartTime.UTC().Format(time.RFC3339Nano)
		}
		current[module.Name] = observedModuleStatus{status: module.Status, port: module.Port, startTime: startTime}
	}
	return current
}

func (s *Server) seedModuleStatuses(current map[string]observedModuleStatus) {
	baseline := make(map[string]observedModuleStatus, len(current))
	for name, module := range current {
		baseline[name] = module
	}
	s.mu.Lock()
	s.prevState = baseline
	s.mu.Unlock()
}

func (s *Server) reconcileModuleStatuses(current map[string]observedModuleStatus) []pendingModuleEvent {
	s.mu.Lock()
	if s.prevState == nil {
		s.prevState = make(map[string]observedModuleStatus)
	}
	pending := make([]pendingModuleEvent, 0)
	for name, module := range current {
		if previous, exists := s.prevState[name]; exists && previous == module {
			continue
		}
		s.prevState[name] = module
		payload := map[string]interface{}{
			"name": name, "status": module.status, "port": module.port,
		}
		if module.startTime != "" {
			payload["start_time"] = module.startTime
		}
		pending = append(pending, pendingModuleEvent{name: "module_status_changed", payload: payload})
	}
	for name := range s.prevState {
		if _, exists := current[name]; exists {
			continue
		}
		delete(s.prevState, name)
		pending = append(pending,
			pendingModuleEvent{name: "module_uninstalled", payload: map[string]interface{}{"name": name}},
			pendingModuleEvent{name: "module_status_changed", payload: map[string]interface{}{"name": name, "status": "uninstalled"}},
		)
	}
	s.mu.Unlock()
	return pending
}

func (s *Server) publishModuleEvents(pending []pendingModuleEvent) {
	for _, event := range pending {
		s.bus.Publish(event.name, event.payload)
	}
}

// ── SSE ──────────────────────────────────────────────────────────────────────

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	windowID := strings.TrimSpace(r.URL.Query().Get("window_id"))
	nativeID := strings.TrimSpace(r.URL.Query().Get("native_window_id"))
	if nativeID != "" && windowID == "" {
		http.Error(w, "native UI window requires an event window id", http.StatusBadRequest)
		return
	}
	if windowID != "" {
		// Only the authenticated management shell may register as an action
		// executor. /api/v1/debug/events remains an observation stream and cannot
		// impersonate a live browser window.
		if r.URL.Path != "/api/v1/events" || !validDebugUIWindowID(windowID) {
			http.Error(w, "invalid debug UI window id", http.StatusBadRequest)
			return
		}
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := s.bus.Subscribe()
	defer s.bus.Unsubscribe(ch)
	var broker *debugUIBroker
	var generation uint64
	var generationEpoch string
	if windowID != "" {
		broker = s.getDebugUIBroker()
		var err error
		var window debugUIWindowView
		generation, window, err = s.registerSSEUIWindow(r, broker, windowID, nativeID)
		if err != nil {
			status := http.StatusServiceUnavailable
			var requestError *debugUIRequestError
			if errors.As(err, &requestError) {
				status = requestError.Status
			}
			http.Error(w, err.Error(), status)
			return
		}
		generationEpoch = window.GenerationEpoch
		defer broker.disconnectWindow(windowID, generation)
	}

	connected := map[string]interface{}{"status": "connected"}
	if windowID != "" {
		connected["window_id"] = windowID
		connected["generation_epoch"] = generationEpoch
		connected["generation"] = generation
	}
	if err := sseEvent(w, flusher, "connected", connected); err != nil {
		return
	}
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case ev, ok := <-ch:
			if !ok || !s.streamAdmitted(r) {
				return
			}
			if ev.Name == debugUIActionEvent {
				target, targetGeneration, targeted := debugUIEventTarget(ev.Payload)
				if !targeted || broker == nil || target != windowID || targetGeneration != generation ||
					!broker.isCurrentWindow(windowID, generation) {
					continue
				}
			}
			if err := sseEvent(w, flusher, ev.Name, ev.Payload); err != nil {
				return
			}
		case <-keepalive.C:
			if !s.streamAdmitted(r) {
				return
			}
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// streamAdmitted repeats the access decision for a stream that is already open:
// the user may have closed the network or signed that browser out since.
func (s *Server) streamAdmitted(r *http.Request) bool {
	s.cfgMu.RLock()
	onlyLocalhost := s.cfg != nil && s.cfg.OnlyLocalhost
	s.cfgMu.RUnlock()
	if onlyLocalhost && !requestIsLoopback(r) {
		return false
	}
	// The debug port has no admin token; its own rules admitted the request.
	return r.URL.Path == "/api/v1/debug/events" || !s.requiresAdminToken(r) || s.remoteAuthorized(r)
}

func sseEvent(w http.ResponseWriter, f http.Flusher, name string, payload interface{}) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		return err
	}
	f.Flush()
	return nil
}
