// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// SetSelfUpdater gives all frontends the same verified host lifecycle. The
// normal API uses its existing LAN/admin/CSRF policy, independently of whether
// the optional diagnostic listener is enabled.
func (s *Server) SetSelfUpdater(start func(string, func(string, string)) string, cancel func() string) {
	s.SetDebugUpdaterWithObserver(start)
	s.debugMu.Lock()
	s.selfUpdateCancel = cancel
	s.debugMu.Unlock()
}

// SetSelfUpdatePackage identifies the installed artifact to update. Only the
// host sets this value; browser clients cannot turn a portable executable into
// an application bundle by choosing different update metadata.
func (s *Server) SetSelfUpdatePackage(kind string) {
	s.debugMu.Lock()
	s.selfUpdatePackage = kind
	s.debugMu.Unlock()
}

func (s *Server) selfUpdatePackageKind() string {
	s.debugMu.Lock()
	defer s.debugMu.Unlock()
	return s.selfUpdatePackage
}

// PublishSelfUpdate retains the last progress event for a browser opened or
// reconnected during an update. The host alone publishes these events.
func (s *Server) PublishSelfUpdate(name string, payload interface{}) {
	if name == "self_update" {
		if progress, ok := payload.(map[string]interface{}); ok {
			copy := make(map[string]interface{}, len(progress))
			for key, value := range progress {
				copy[key] = value
			}
			s.debugMu.Lock()
			s.selfUpdateState = copy
			s.debugMu.Unlock()
		}
	}
	s.PublishEvent(name, payload)
}

func (s *Server) selfUpdateAccepted() bool {
	s.debugMu.Lock()
	accepted := s.debugUpdateAccepted
	s.debugMu.Unlock()
	return accepted == nil || accepted()
}

func (s *Server) handleSelfUpdateStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.debugMu.Lock()
	state := map[string]interface{}{"supported": s.debugUpdater != nil && s.selfUpdateCancel != nil, "current": s.cfg.Version, "stage": "idle"}
	for key, value := range s.selfUpdateState {
		state[key] = value
	}
	state["update_package"] = s.selfUpdatePackage
	s.debugMu.Unlock()
	state["update_accepted"] = s.selfUpdateAccepted()
	jsonOK(w, state)
}

func (s *Server) handleSelfUpdateStart(w http.ResponseWriter, r *http.Request) {
	s.debugMu.Lock()
	start := s.debugUpdater
	s.debugMu.Unlock()
	if start == nil {
		jsonErr(w, "self-update is unavailable in this host", http.StatusConflict)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || !json.Valid(raw) || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		jsonErr(w, "expected one bounded update manifest object", http.StatusBadRequest)
		return
	}
	// No browser-supplied URL is downloaded here. The shared host updater first
	// verifies the release signature, product, platform and version, then hash
	// checks the download before it can claim a restart.
	if message := start(string(raw)); message != "" {
		jsonErr(w, message, http.StatusConflict)
		return
	}
	jsonOK(w, map[string]interface{}{"accepted": true})
}

func (s *Server) handleSelfUpdateCancel(w http.ResponseWriter, r *http.Request) {
	s.debugMu.Lock()
	cancel := s.selfUpdateCancel
	s.debugMu.Unlock()
	if cancel == nil {
		jsonErr(w, "self-update is unavailable in this host", http.StatusConflict)
		return
	}
	if message := cancel(); message != "" {
		jsonErr(w, message, http.StatusConflict)
		return
	}
	jsonOK(w, map[string]interface{}{"accepted": true})
}
