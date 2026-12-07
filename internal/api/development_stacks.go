// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"runtime"

	"github.com/quardexus/multidex/internal/stackmanager"
)

const shellStackOwner = "shell-administrator"

func (s *Server) developmentStackManager() (*stackmanager.Manager, error) {
	s.stackManagerMu.Lock()
	defer s.stackManagerMu.Unlock()
	if s.stackManagerClosed {
		return nil, &stackmanager.Failure{Code: "host_stopping", Message: "Development environments are stopping."}
	}
	if s.stackManager != nil {
		return s.stackManager, nil
	}
	if s.securityDir == "" || !filepath.IsAbs(s.securityDir) {
		return nil, &stackmanager.Failure{Code: "storage_unavailable", Message: "Protected development environment storage is unavailable."}
	}
	m, err := stackmanager.Open(filepath.Join(s.securityDir, "development-environments"), stackmanager.Options{Host: stackmanager.Target{OS: runtime.GOOS, Arch: runtime.GOARCH}, Managed: true, PackagePolicy: s.enforcePackagePolicy, AppCounts: s.installedAppCountsByStack})
	if err == nil {
		s.stackManager = m
	}
	return m, err
}

func (s *Server) closeStackManager() {
	s.stackManagerMu.Lock()
	s.stackManagerClosed = true
	m := s.stackManager
	s.stackManagerMu.Unlock()
	if m != nil {
		m.Close()
	}
}

// ProbeDevelopmentEnvironmentsInBackground triggers a silent host environment
// discovery pass on startup so installed SDKs appear without manual scanning
// and without adding historical noise to the operations journal.
func (s *Server) ProbeDevelopmentEnvironmentsInBackground() {
	m, err := s.developmentStackManager()
	if err != nil {
		return
	}
	m.ProbeBackground()
}

func (s *Server) registerDevelopmentStackRoutes(mux *http.ServeMux) {
	s.registerDevelopmentProjectRoutes(mux)
	base := "/api/v1/development/stacks"
	mux.HandleFunc("GET "+base, s.handleStackCatalog)
	for _, action := range []string{"probe", "attach", "prepare"} {
		mux.HandleFunc("POST "+base+"/"+action, func(w http.ResponseWriter, r *http.Request) { s.handleStackAction(w, r, action) })
	}
	mux.HandleFunc("POST "+base+"/providers", func(w http.ResponseWriter, r *http.Request) { s.handleStackAction(w, r, "register_provider") })
	mux.HandleFunc("PUT "+base+"/providers/{provider}", func(w http.ResponseWriter, r *http.Request) { s.handleStackAction(w, r, "update_provider") })
	mux.HandleFunc("POST "+base+"/providers/import", s.handleProviderPackageUpload)
	mux.HandleFunc("GET "+base+"/providers/{provider}/versions/{version}/resources/{kind}", s.handleProviderResource)
	mux.HandleFunc("DELETE "+base+"/environments/{id}", func(w http.ResponseWriter, r *http.Request) { s.handleStackAction(w, r, "remove") })
	mux.HandleFunc("GET "+base+"/operations", s.handleStackRequestOperation)
	mux.HandleFunc("GET "+base+"/operations/{id}", s.handleStackOperation)
	mux.HandleFunc("POST "+base+"/operations/{id}/cancel", s.handleStackCancel)
	mux.HandleFunc("PUT "+base+"/preferences", s.handleStackPreferences)
}

func stackError(w http.ResponseWriter, err error) {
	var failure *stackmanager.Failure
	status := http.StatusInternalServerError
	if !errors.As(err, &failure) {
		failure = &stackmanager.Failure{Code: "environment_failed", Message: err.Error()}
	}
	switch failure.Code {
	case "invalid_request", "invalid_provider", "invalid_adapter", "invalid_provider_package", "invalid_package", "unknown_action", "state_limit",
		"invalid_choice", "unknown_profile", "invalid_target", "source_choice_required", "profile_backend_mismatch", "invalid_entrypoint", "invalid_source_policy", "reserved_provider", "invalid_profile", "invalid_capability", "adapter_required", "base_ref_required":
		status = http.StatusBadRequest
	case "operation_unknown", "provider_unknown", "environment_unknown", "plan_unknown":
		status = http.StatusNotFound
	case "request_conflict", "revision_conflict", "provider_version_conflict", "provider_publisher_mismatch", "provider_package_required", "environment_in_use", "environment_changed", "environment_unavailable", "lease_conflict", "target_unavailable", "build_choices_required", "runtime_missing", "preparation_unavailable", "bootstrap_unavailable", "bootstrap_cycle", "no_profiles":
		status = http.StatusConflict
	case "host_stopping", "storage_unavailable":
		status = http.StatusServiceUnavailable
	case "operation_limit":
		status = http.StatusTooManyRequests
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": failure.Message, "code": failure.Code, "retryable": failure.Retryable})
}

func decodeStackBody(w http.ResponseWriter, r *http.Request, out any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return &stackmanager.Failure{Code: "invalid_request", Message: "Invalid development request: " + err.Error()}
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return &stackmanager.Failure{Code: "invalid_request", Message: "The request must contain one JSON object."}
	}
	return nil
}

func (s *Server) handleStackCatalog(w http.ResponseWriter, _ *http.Request) {
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	value, err := m.AdminCatalog()
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, value)
}

func (s *Server) handleStackAction(w http.ResponseWriter, r *http.Request, action string) {
	// Do not decode Action from client JSON: URL owns the effect and prevents a
	// body for an innocuous action from being reused for a different mutation.
	var body struct {
		RequestID       string                 `json:"request_id"`
		ProviderID      string                 `json:"provider_id,omitempty"`
		ProfileID       string                 `json:"profile_id,omitempty"`
		EnvironmentID   string                 `json:"environment_id,omitempty"`
		ProviderVersion string                 `json:"provider_version,omitempty"`
		ExpectedVersion string                 `json:"expected_version,omitempty"`
		Executable      string                 `json:"executable,omitempty"`
		Version         string                 `json:"version,omitempty"`
		Provider        *stackmanager.Provider `json:"provider,omitempty"`
	}
	if err := decodeStackBody(w, r, &body); err != nil {
		stackError(w, err)
		return
	}
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	if action == "update_provider" && (body.Provider == nil || body.Provider.ID != r.PathValue("provider")) {
		stackError(w, &stackmanager.Failure{Code: "invalid_provider", Message: "The provider identity must match the update URL."})
		return
	}
	environmentID := r.PathValue("id")
	if body.EnvironmentID != "" {
		if action != "prepare" {
			stackError(w, &stackmanager.Failure{Code: "invalid_request", Message: "A base environment may be selected only for profile preparation; other actions use their URL target."})
			return
		}
		environmentID = body.EnvironmentID
	}
	value, err := m.Start(r.Context(), shellStackOwner, stackmanager.Request{RequestID: body.RequestID, Action: action, Origin: "settings", ProviderID: body.ProviderID, ProfileID: body.ProfileID, ProviderVersion: body.ProviderVersion, ExpectedVersion: body.ExpectedVersion, EnvironmentID: environmentID, Executable: body.Executable, Version: body.Version, Provider: body.Provider})
	if err != nil {
		stackError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Server) handleStackRequestOperation(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("request_id")
	if id == "" {
		stackError(w, &stackmanager.Failure{Code: "invalid_request", Message: "request_id is required."})
		return
	}
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	value, err := m.RequestOperation(shellStackOwner, id)
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, value)
}

func (s *Server) handleStackOperation(w http.ResponseWriter, r *http.Request) {
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	value, err := m.AdminOperation(r.PathValue("id"))
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, value)
}

func (s *Server) handleStackCancel(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		var body struct{}
		if err := decodeStackBody(w, r, &body); err != nil {
			stackError(w, err)
			return
		}
	}
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	value, err := m.AdminCancel(r.PathValue("id"))
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, value)
}

func (s *Server) handleStackPreferences(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Revision uint64            `json:"revision"`
		Defaults map[string]string `json:"defaults"`
	}
	if err := decodeStackBody(w, r, &body); err != nil {
		stackError(w, err)
		return
	}
	if body.Defaults == nil {
		stackError(w, &stackmanager.Failure{Code: "invalid_request", Message: "defaults must be an object."})
		return
	}
	m, err := s.developmentStackManager()
	if err != nil {
		stackError(w, err)
		return
	}
	revision, err := m.SetDefaults(body.Revision, body.Defaults)
	if err != nil {
		stackError(w, err)
		return
	}
	jsonOK(w, map[string]any{"revision": revision})
}
