// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"runtime"
)

// The observer must report failed/cancelled only AFTER it has stopped all
// download/apply work and released its update lock. Accepted is not completion.
type debugObservedUpdater func(manifestJSON string, observe func(stage, updateError string)) string

type debugUpdateOperation struct {
	OperationID string `json:"operation_id"`
	Identity    string `json:"identity"`
	PID         int    `json:"pid"`
	Stage       string `json:"stage"`
	Terminal    bool   `json:"terminal"`
	Updated     bool   `json:"updated"`
	From        string `json:"from"`
	To          string `json:"to,omitempty"`
	Current     string `json:"current"`
	Error       string `json:"error,omitempty"`
}

// Retaining every accepted key for this process lifetime is intentional:
// evicting even a terminal ID would allow a delayed retry to trigger again.
const maxDebugUpdateOperations = 64

// SetDebugUpdateAccepted exposes the native watchdog's final acceptance, not
// merely an HTTP listener or frontend-ready marker. Nil means unsupported.
func (s *Server) SetDebugUpdateAccepted(fn func() bool) {
	s.debugMu.Lock()
	s.debugUpdateAccepted = fn
	s.debugMu.Unlock()
}

func (s *Server) SetDebugUpdaterWithObserver(fn func(string, func(string, string)) string) {
	s.debugMu.Lock()
	defer s.debugMu.Unlock()
	s.debugObservedUpdater = fn
	if fn == nil {
		s.debugUpdater = nil
	} else {
		s.debugUpdater = func(raw string) string { return fn(raw, nil) }
	}
}

func validDebugUpdateOperationID(id string) bool {
	if len(id) < 1 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == ':') {
			return false
		}
	}
	return true
}

func (s *Server) debugUpdateIdentity(w http.ResponseWriter, r *http.Request) (string, bool) {
	identity := s.cfg.DebugIdentity()
	if identity != "" && r.Header.Get(debugTargetHeader) != identity {
		jsonErr(w, "operation_id requires the exact managed debug target header", http.StatusConflict)
		return "", false
	}
	return identity, true
}

// Empty requests retain the legacy debug contract. Explicit operation IDs use
// a bounded, identity-bound ledger reserved before ANY channel or host call.
func (s *Server) handleTrackedDebugUpdate(w http.ResponseWriter, r *http.Request) bool {
	var request struct {
		OperationID string `json:"operation_id"`
		ExpectedPID *int   `json:"expected_pid,omitempty"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	err := dec.Decode(&request)
	if err == io.EOF {
		return false
	}
	if err != nil {
		jsonErr(w, "invalid debug update request: "+err.Error(), http.StatusBadRequest)
		return true
	}
	if err := dec.Decode(new(interface{})); err != io.EOF {
		jsonErr(w, "debug update request must contain one JSON object", http.StatusBadRequest)
		return true
	}
	if request.ExpectedPID != nil && *request.ExpectedPID != os.Getpid() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": "debug update target process changed", "code": "update_process_mismatch", "pid": os.Getpid(), "identity": s.cfg.DebugIdentity()})
		return true
	}
	if request.OperationID == "" {
		return false
	}
	if !validDebugUpdateOperationID(request.OperationID) {
		jsonErr(w, "operation_id must be 1-128 ASCII letters, digits, dots, colons, underscores or hyphens", http.StatusBadRequest)
		return true
	}
	identity, ok := s.debugUpdateIdentity(w, r)
	if !ok {
		return true
	}
	key := identity + "\x00" + request.OperationID
	s.debugMu.Lock()
	if old, exists := s.debugUpdates[key]; exists {
		s.debugMu.Unlock()
		jsonOK(w, old)
		return true
	}
	updater, observed := s.debugUpdater, s.debugObservedUpdater
	if updater == nil {
		s.debugMu.Unlock()
		jsonErr(w, "this run mode cannot self-update (no desktop restart path); update the process externally", http.StatusConflict)
		return true
	}
	if len(s.debugUpdates) >= maxDebugUpdateOperations {
		s.debugMu.Unlock()
		jsonErr(w, "debug update operation capacity reached; retained IDs cannot be replayed until process restart", http.StatusServiceUnavailable)
		return true
	}
	if s.debugUpdates == nil {
		s.debugUpdates = make(map[string]debugUpdateOperation)
	}
	op := debugUpdateOperation{OperationID: request.OperationID, Identity: identity, PID: os.Getpid(), Stage: "checking", From: s.cfg.Version, Current: s.cfg.Version}
	s.debugUpdates[key] = op
	s.debugMu.Unlock()
	set := func(update func(*debugUpdateOperation)) debugUpdateOperation {
		s.debugMu.Lock()
		defer s.debugMu.Unlock()
		op := s.debugUpdates[key]
		if !op.Terminal {
			update(&op)
			s.debugUpdates[key] = op
		}
		return op
	}
	fail := func(message string) {
		jsonOK(w, set(func(op *debugUpdateOperation) {
			op.Stage = "failed"
			op.Terminal = true
			op.Error = boundedDebugUpdateError(message)
		}))
	}
	product := s.cfg.UpdateProduct
	if product == "" {
		product = "multidex"
	}
	manifest, raw, err := fetchHostUpdateManifest(r.Context(), product, runtime.GOOS+"-"+runtime.GOARCH, s.cfg.Version, s.selfUpdatePackageKind())
	if err != nil {
		fail("check update channel: " + err.Error())
		return true
	}
	if manifest == nil {
		jsonOK(w, set(func(op *debugUpdateOperation) { op.Stage = "no_update"; op.Terminal = true }))
		return true
	}
	if len(manifest.Version) > 128 {
		fail("check update channel: version is unreasonably large")
		return true
	}
	set(func(op *debugUpdateOperation) { op.To = manifest.Version; op.Stage = "accepted" })
	observe := func(stage, updateError string) {
		set(func(op *debugUpdateOperation) {
			switch stage {
			case "downloading", "launching":
				op.Stage = stage
			case "failed", "cancelled":
				op.Stage, op.Terminal, op.Error = stage, true, boundedDebugUpdateError(updateError)
			}
		})
	}
	var triggerError string
	if observed != nil {
		triggerError = observed(string(raw), observe)
	} else {
		triggerError = updater(string(raw))
	}
	if triggerError != "" {
		fail("start update: " + triggerError)
		return true
	}
	// The observer may already have completed a very fast failure. Do not
	// overwrite its terminal state when the synchronous trigger returns.
	s.debugMu.Lock()
	result := s.debugUpdates[key]
	result.Updated = true
	s.debugUpdates[key] = result
	s.debugMu.Unlock()
	jsonOK(w, result)
	return true
}

func boundedDebugUpdateError(message string) string {
	if len(message) > 2048 {
		return message[:2048]
	}
	return message
}

func (s *Server) handleDebugUpdateStatus(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("operation_id")
	if !validDebugUpdateOperationID(id) {
		jsonErr(w, "a valid operation_id is required", http.StatusBadRequest)
		return
	}
	identity, ok := s.debugUpdateIdentity(w, r)
	if !ok {
		return
	}
	s.debugMu.Lock()
	op, exists := s.debugUpdates[identity+"\x00"+id]
	s.debugMu.Unlock()
	if !exists {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": "update operation not found in this process", "code": "update_operation_not_found", "pid": os.Getpid(), "identity": identity})
		return
	}
	jsonOK(w, op)
}
