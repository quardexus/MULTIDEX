// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/agent"
)

// toolPolicyRoutes decide what an agent may do. They exist only on the main
// listener: neither /sessions, the debug port nor MCP has them.
func toolPolicyRoutes(s *Server) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /{id}/tools":                 s.handleToolPolicyGet,
		"PUT /{id}/tools":                 s.handleToolPolicyPut,
		"GET /{id}/approvals":             s.handleToolApprovalList,
		"POST /{id}/approvals/{approval}": s.handleToolApprovalDecide,
	}
}

func (s *Server) registerToolPolicyRoutes(mux *http.ServeMux, prefix string) {
	routes := map[string]http.HandlerFunc{}
	for pattern, handler := range toolPolicyRoutes(s) {
		method, path, _ := strings.Cut(pattern, " ")
		handler = s.instanceRoute(path, handler)
		if !methodIsSafe(method) {
			handler = s.appProcessOnly(handler)
		}
		routes[method+" "+prefix+"/instances"+path] = s.withConversations(handler)
	}
	registerProviderMethods(mux, routes)
	// Exact paths have no methodless fallback, like /instances/history.
	mux.HandleFunc("GET "+prefix+"/instances/approvals", s.withConversations(s.handleToolApprovalWait))
	mux.HandleFunc("GET "+prefix+"/instances/capabilities", s.handleInstanceCapabilities)
}

// appProcessOnly refuses the app's windows: one opened on another device holds
// a frame token of the same app.
func (s *Server) appProcessOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner, ok := s.instanceOwner(w, r)
		if !ok {
			return
		}
		if token := strings.TrimSpace(r.Header.Get(appTokenHeader)); owner.Kind != "app" || strings.Count(token, ".") != 1 {
			jsonStatus(w, http.StatusForbidden, &agent.Error{Code: "process_credential_required", Detail: "only the app's own process may do this, not a window of the app"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleToolPolicyGet(w http.ResponseWriter, r *http.Request) {
	view, err := s.conversations.ToolPolicy(r.PathValue("id"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, view)
}

func (s *Server) handleToolPolicyPut(w http.ResponseWriter, r *http.Request) {
	var update agent.ToolPolicyUpdate
	if err := decodeStrictJSONBody(w, r, maxToolPolicyBody, &update); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	view, err := s.conversations.SetToolPolicy(r.Context(), r.PathValue("id"), update)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, view)
}

func (s *Server) handleToolApprovalList(w http.ResponseWriter, r *http.Request) {
	approvals, err := s.conversations.ToolApprovals(r.PathValue("id"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, map[string]interface{}{"approvals": approvals})
}

func (s *Server) handleToolApprovalDecide(w http.ResponseWriter, r *http.Request) {
	var answer agent.ToolApprovalDecision
	if err := decodeStrictJSONBody(w, r, maxApprovalBody, &answer); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	receipt, err := s.conversations.DecideToolApproval(r.PathValue("id"), r.PathValue("approval"), answer)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, receipt)
}

// handleToolApprovalWait is one waiting read for all agents of the calling app.
func (s *Server) handleToolApprovalWait(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	wait, err := approvalWait(r.URL.Query().Get("wait"))
	if err != nil {
		conversationError(w, err)
		return
	}
	list, err := s.conversations.WaitToolApprovals(r.Context(), owner, r.URL.Query().Get("revision"), wait)
	if err != nil {
		conversationError(w, err)
		return
	}
	// The credential may have been revoked while the request waited.
	if s.instanceCredentialCurrent(w, r, owner, token) {
		jsonOK(w, list)
	}
}

// approvalWait reads "25s" like the bus inbox, or plain seconds.
func approvalWait(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	wait, err := time.ParseDuration(raw)
	if seconds, plain := strconv.Atoi(raw); plain == nil {
		wait, err = time.Duration(min(max(seconds, -1), 3600))*time.Second, nil
	}
	if err != nil || wait < 0 || wait > agent.MaxToolApprovalWait {
		return 0, &agent.Error{Code: "invalid", Detail: "wait must be between 0s and 25s"}
	}
	return wait, nil
}

type instanceCapabilities struct {
	Revision string              `json:"revision"`
	Host     []agent.HostTool    `json:"host"`
	Apps     []instanceCapsOfApp `json:"apps"`
}

type instanceCapsOfApp struct {
	App     string               `json:"app"`
	Title   string               `json:"title"`
	Version string               `json:"version"`
	Tools   []instanceCapability `json:"tools"`
}

type instanceCapability struct {
	Tool        string `json:"tool"`
	Title       string `json:"title"`
	Description string `json:"description"`
	SideEffects string `json:"side_effects"`
	Confirm     bool   `json:"confirm"`
	Consequence string `json:"consequence"`
	Kind        string `json:"kind"`
}

// handleInstanceCapabilities lists what an agent of this Multidex can call, so
// that its owner can choose. An app's own /bus/registry shows only declared uses.
func (s *Server) handleInstanceCapabilities(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.instanceOwner(w, r); !ok {
		return
	}
	list := instanceCapabilities{Host: agent.HostTools(), Apps: []instanceCapsOfApp{}}
	for _, name := range s.appRegistry.Names() {
		entry, found := s.appRegistry.Describe(name)
		if !found {
			continue
		}
		app := instanceCapsOfApp{App: name, Title: agentIndexTitle(entry.Title), Version: entry.Version}
		for _, capability := range agentCapabilityNames(entry) {
			view, found := s.appRegistry.Capability(name, capability)
			if !found {
				continue
			}
			app.Tools = append(app.Tools, instanceCapability{Tool: capability, Title: agentIndexTitle(view.Tool.Title), Description: agentDiscoverySummary(view.Tool.Description, 199),
				SideEffects: view.Tool.SideEffects, Confirm: view.Tool.Confirm, Consequence: view.Tool.Consequence, Kind: view.Kind})
		}
		if len(app.Tools) > 0 {
			list.Apps = append(list.Apps, app)
		}
	}
	// A digest stays the same across restarts, unlike the registry's counter.
	raw, err := json.Marshal(list)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusInternalServerError)
		return
	}
	digest := sha256.Sum256(raw)
	list.Revision = hex.EncodeToString(digest[:8])
	jsonOK(w, list)
}
