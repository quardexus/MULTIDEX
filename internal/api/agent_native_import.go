// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
)

// Collection literals cannot acquire a methodless fallback beside the existing
// /instances/{id} and /sessions/{id} method-qualified routes.
func (s *Server) registerNativeConversationRoutes(mux *http.ServeMux, prefix string) {
	for pattern, handler := range map[string]http.HandlerFunc{
		"GET " + prefix + "/native/sessions":           s.handleNativeSessionDiscovery,
		"POST " + prefix + "/native/assignments":       s.handleNativeSourceAssignment,
		"POST " + prefix + "/sessions/import":          s.handleNativeSessionImport,
		"GET " + prefix + "/instances/native-sessions": s.handleAssignedNativeSources,
		"POST " + prefix + "/instances/import":         s.handleNativeSessionImport,
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if s.conversations == nil {
				jsonErr(w, "conversation service is unavailable", http.StatusServiceUnavailable)
				return
			}
			handler(w, r)
		})
	}
}

func nativeImportError(w http.ResponseWriter, err error) {
	var failure *agent.Error
	if errors.As(err, &failure) {
		switch failure.Code {
		case "unavailable":
			jsonStatus(w, http.StatusServiceUnavailable, failure)
			return
		case "unauthorized":
			jsonStatus(w, http.StatusUnauthorized, failure)
			return
		}
	}
	conversationError(w, err)
}

func (s *Server) nativeHostOwner(w http.ResponseWriter, r *http.Request) (agent.AgentOwner, bool) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return owner, false
	}
	if owner != agent.MainAgentOwner() {
		jsonErr(w, "native source discovery and assignment require the host", http.StatusForbidden)
		return agent.AgentOwner{}, false
	}
	return owner, true
}

func nativePageLimit(r *http.Request) (int, error) {
	limit, err := conversationLimit(r, "limit", 50, 200)
	if err == nil && limit == 0 {
		err = &agent.Error{Code: "invalid", Detail: "limit must be between 1 and 200"}
	}
	return limit, err
}

func (s *Server) handleNativeSessionDiscovery(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.nativeHostOwner(w, r)
	if !ok {
		return
	}
	limit, err := nativePageLimit(r)
	if err != nil {
		nativeImportError(w, err)
		return
	}
	provider := r.URL.Query().Get("provider")
	if !validCatalogProvider(provider) {
		jsonErr(w, "a valid provider is required", http.StatusBadRequest)
		return
	}
	page, err := s.conversations.DiscoverNativeSessions(r.Context(), owner, provider, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		nativeImportError(w, err)
		return
	}
	jsonOK(w, page)
}

func (s *Server) handleNativeSourceAssignment(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.nativeHostOwner(w, r); !ok {
		return
	}
	var input struct {
		SourceRef string `json:"source_ref"`
		App       string `json:"app"`
		Cwd       string `json:"cwd,omitempty"`
	}
	if err := decodeStrictJSONBody(w, r, 4096, &input); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !moduleNameRe.MatchString(input.App) || !s.moduleExists(input.App) {
		jsonErr(w, "installed application not found", http.StatusNotFound)
		return
	}
	view, err := s.conversations.AssignNativeSourceWorkspace(r.Context(), input.SourceRef, agent.AgentOwner{Kind: "app", ID: input.App}, input.Cwd)
	if err != nil {
		nativeImportError(w, err)
		return
	}
	jsonOK(w, view)
}

func (s *Server) handleAssignedNativeSources(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	limit, err := nativePageLimit(r)
	if err != nil {
		nativeImportError(w, err)
		return
	}
	page, err := s.conversations.AssignedNativeSources(owner, r.URL.Query().Get("cursor"), limit)
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	if err != nil {
		nativeImportError(w, err)
		return
	}
	jsonOK(w, page)
}

func (s *Server) handleNativeSessionImport(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	if strings.Contains(r.URL.Path, "/sessions/import") && owner != agent.MainAgentOwner() {
		jsonErr(w, "main session imports require the host", http.StatusForbidden)
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	var input agent.NativeImportRequest
	if err := decodeStrictJSONBody(w, r, 4096, &input); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	view, err := s.conversations.ImportNativeSessionAuthorized(r.Context(), owner, input, func() bool {
		return owner.Kind != "app" || s.revalidateAppCredential(r, token, owner.ID)
	})
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	if err != nil {
		nativeImportError(w, err)
		return
	}
	status := http.StatusAccepted
	if view.Replayed {
		status = http.StatusOK
	}
	jsonStatus(w, status, view)
}

// Both prefixes use the existing owner guard. A host cannot use the native
// transcript route to combine app-owned history into the main conversation.
func (s *Server) nativeHistoryOwner(w http.ResponseWriter, r *http.Request) (agent.AgentOwner, bool) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return owner, false
	}
	if err := s.conversations.AuthorizeSession(owner, r.PathValue("id")); err != nil {
		nativeImportError(w, err)
		return owner, false
	}
	return owner, true
}

func (s *Server) handleNativeHistory(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.nativeHistoryOwner(w, r)
	if !ok {
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	limit, err := nativePageLimit(r)
	if err != nil {
		nativeImportError(w, err)
		return
	}
	view := r.URL.Query().Get("view")
	if view == "" {
		view = "archive"
	}
	page, err := s.conversations.NativeHistory(r.PathValue("id"), view, r.URL.Query().Get("cursor"), limit)
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	if err != nil {
		nativeImportError(w, err)
		return
	}
	jsonOK(w, page)
}

func (s *Server) handleNativeHistoryText(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.nativeHistoryOwner(w, r)
	if !ok {
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	limit, err := conversationLimit(r, "limit", 2048, 65536)
	if err != nil || limit < 4 {
		jsonErr(w, "limit must be between 4 and 65536 bytes", http.StatusBadRequest)
		return
	}
	var offset int64
	if raw := r.URL.Query().Get("offset"); raw != "" {
		offset, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || offset < 0 {
			jsonErr(w, "offset must be a nonnegative byte offset", http.StatusBadRequest)
			return
		}
	}
	page, err := s.conversations.NativeHistoryText(r.PathValue("id"), r.URL.Query().Get("ref"), offset, limit)
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	if err != nil {
		nativeImportError(w, err)
		return
	}
	jsonOK(w, page)
}

func (s *Server) handleNativeImportCancel(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.nativeHistoryOwner(w, r)
	if !ok {
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	var input struct{}
	if err := decodeStrictJSONBody(w, r, 4096, &input); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	view, err := s.conversations.CancelNativeImport(r.PathValue("id"))
	if err != nil {
		nativeImportError(w, err)
		return
	}
	jsonOK(w, view)
}
