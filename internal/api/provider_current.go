// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/securematerial"
)

const currentProviderPath = "/api/v1/agent/current-route"
const currentProviderSchema = "mdx-current-provider/1"

// Only the main shell publishes this preference. App discovery contains no
// conversation ID, messages, native resume binding or provider credentials.
type currentProviderRecord struct {
	Schema string `json:"schema"`
	agent.ComposerRoute
}

func (s *Server) loadCurrentProviderLocked() error {
	if s.currentProviderLoaded {
		return nil
	}
	if s.securityDir == "" {
		return fmt.Errorf("current provider preference storage is unavailable")
	}
	data, err := os.ReadFile(filepath.Join(s.securityDir, "main-agent-route.json"))
	if errors.Is(err, os.ErrNotExist) {
		s.currentProviderLoaded = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("current provider preference could not be read")
	}
	var saved currentProviderRecord
	if len(data) > 4096 || json.Unmarshal(data, &saved) != nil || saved.Schema != currentProviderSchema ||
		saved.Revision == 0 || saved.Revision > 9007199254740991 || saved.UpdatedAt.IsZero() || !agent.ValidComposerRoute(saved.ComposerRoute) {
		return fmt.Errorf("current provider preference is invalid")
	}
	s.currentProvider, s.currentProviderLoaded = saved.ComposerRoute, true
	return nil
}

func (s *Server) currentProviderRoute() (agent.ComposerRoute, error) {
	s.currentProviderMu.Lock()
	defer s.currentProviderMu.Unlock()
	if err := s.loadCurrentProviderLocked(); err != nil {
		return agent.ComposerRoute{}, err
	}
	return s.currentProvider, nil
}

func (s *Server) handleCurrentProvider(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		route, err := s.currentProviderRoute()
		if err != nil {
			jsonErr(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		jsonOK(w, route)
		return
	}
	var request agent.ComposerRouteUpdate
	if err := decodeStrictJSONBody(w, r, 2048, &request); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	next := agent.ComposerRoute{Provider: request.Provider, Model: request.Model, Effort: request.Effort}
	if request.ExpectedRevision == nil || !agent.ValidComposerRoute(next) {
		jsonErr(w, "provider, model, effort and expected_revision must describe one complete selection", http.StatusBadRequest)
		return
	}
	s.currentProviderMu.Lock()
	defer s.currentProviderMu.Unlock()
	if err := s.loadCurrentProviderLocked(); err != nil {
		jsonErr(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	previous := s.currentProvider
	if previous.Revision > 0 && previous.Provider == next.Provider && previous.Model == next.Model && previous.Effort == next.Effort {
		jsonOK(w, previous)
		return
	}
	if previous.Revision != *request.ExpectedRevision {
		jsonErr(w, "current provider selection changed in another view", http.StatusConflict)
		return
	}
	if previous.Revision >= 9007199254740991 {
		jsonErr(w, "current provider preference revision limit reached", http.StatusServiceUnavailable)
		return
	}
	if r.Context().Err() != nil {
		jsonErr(w, "selection request was cancelled", http.StatusRequestTimeout)
		return
	}
	next.Revision, next.UpdatedAt = previous.Revision+1, time.Now().UTC()
	data, err := json.Marshal(currentProviderRecord{currentProviderSchema, next})
	if err == nil {
		err = securematerial.AtomicWrite(filepath.Join(s.securityDir, "main-agent-route.json"), data, 4096)
	}
	if err != nil {
		jsonErr(w, "current provider preference could not be saved", http.StatusServiceUnavailable)
		return
	}
	s.currentProvider = next
	jsonOK(w, next)
}
