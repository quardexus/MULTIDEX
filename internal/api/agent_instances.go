// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/quardexus/multidex/internal/agent"
)

const agentInstancesPath = "/api/v1/agent/instances"

const (
	maxToolPolicyBody = 256 << 10
	maxApprovalBody   = 16 << 10
)

// Instance ownership isolates stored conversations. An application's agent uses
// the same engine and capabilities as the main agent, unless its tool policy
// narrows them. The caller identity is derived from the existing app credential.
func (s *Server) instanceOwner(w http.ResponseWriter, r *http.Request) (agent.AgentOwner, bool) {
	app, valid := s.optionalAppPrincipal(r)
	if !valid {
		jsonErr(w, "a valid app identity token is required", http.StatusUnauthorized)
		return agent.AgentOwner{}, false
	}
	if app != "" {
		return agent.AgentOwner{Kind: "app", ID: app}, true
	}
	if requestFromUntrustedBrowser(r) {
		jsonErr(w, "installed apps must present their app identity token", http.StatusForbidden)
		return agent.AgentOwner{}, false
	}
	return agent.MainAgentOwner(), true
}

func (s *Server) instanceCredentialCurrent(w http.ResponseWriter, r *http.Request, owner agent.AgentOwner, token string) bool {
	if owner.Kind != "app" || s.revalidateAppCredential(r, token, owner.ID) {
		return true
	}
	jsonErr(w, "app identity expired or changed during the request", http.StatusUnauthorized)
	return false
}

// The same route inventory drives the scoped credential whitelist and handler
// registration, keeping native and browser applications on one contract.
func instanceObservationRoutes(s *Server) map[string]http.HandlerFunc {
	routes := map[string]http.HandlerFunc{
		"GET /{id}":                     s.handleConversationGet,
		"DELETE /{id}":                  s.handleConversationDelete,
		"GET /{id}/requests/{request}":  s.handleConversationRequest,
		"POST /{id}/turns/{turn}/stop":  s.handleConversationStop,
		"GET /{id}/turns/{turn}/text":   s.handleConversationText,
		"GET /{id}/calls":               s.handleCompletionList,
		"GET /{id}/calls/{call}":        s.handleCompletionGet,
		"GET /{id}/calls/{call}/text":   s.handleCompletionText,
		"GET /{id}/calls/{call}/search": s.handleCompletionSearch,
		"GET /{id}/history/search":      s.handleHistorySearch,
		"GET /{id}/history/read":        s.handleHistoryRead,
		"GET /{id}/jobs":                s.handleWorkerList,
		"GET /{id}/jobs/{job}":          s.handleWorkerGet,
		"GET /{id}/context":             s.handleConversationContext,
		"GET /{id}/memory":              s.handleInstanceMemory,
		"PUT /{id}/memory/route":        s.handleConversationMemoryRoute,
	}
	for pattern, handler := range agentWorkspaceRoutes(s) {
		routes[pattern] = handler
	}
	return routes
}

func agentWorkspaceRoutes(s *Server) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"GET /{id}/native/history":                        s.handleNativeHistory,
		"GET /{id}/native/history/text":                   s.handleNativeHistoryText,
		"POST /{id}/native-import/cancel":                 s.handleNativeImportCancel,
		"POST /{id}/memory/record":                        s.handleMemoryRecordSubmission,
		"GET /{id}/memory/operations/{operation}":         s.handleMemoryOperationGet,
		"POST /{id}/memory/operations/{operation}/cancel": s.handleMemorySubmissionCancel,
		"GET /{id}/quota-settings":                        s.handleConversationQuotaSettings,
		"PUT /{id}/quota-settings":                        s.handleConversationQuotaSettings,
		"GET /{id}/questions":                             s.handleAgentQuestionList,
		"GET /{id}/questions/{question}":                  s.handleAgentQuestionGet,
		"POST /{id}/questions/{question}/answer":          s.handleAgentQuestionAnswer,
		"GET /{id}/route":                                 s.handleConversationRoute,
		"PUT /{id}/route":                                 s.handleConversationRoute,
		"GET /{id}/queue":                                 s.handleAgentQueueList,
		"POST /{id}/queue":                                s.handleAgentQueueCreate,
		"DELETE /{id}/queue/{request}":                    s.handleAgentQueueCancel,
		"POST /{id}/queue/{request}/steer":                s.handleAgentQueueSteer,
		"GET /{id}/files":                                 s.handleAgentFileList,
		"POST /{id}/files":                                s.handleAgentFileUpload,
		"GET /{id}/files/{file}/read":                     s.handleAgentFileRead,
		"GET /{id}/files/{file}/content":                  s.handleAgentFileContent,
		"GET /{id}/schedules":                             s.handleAgentScheduleList,
		"POST /{id}/schedules":                            s.handleAgentScheduleCreate,
		"PUT /{id}/schedules/{schedule}":                  s.handleAgentScheduleUpdate,
		"DELETE /{id}/schedules/{schedule}":               s.handleAgentScheduleDelete,
	}
}

func isAgentInstanceRoute(method, path string) bool {
	if path == agentInstancesPath {
		return method == http.MethodGet || method == http.MethodPost
	}
	switch path {
	case agentInstancesPath + "/history", agentInstancesPath + "/native-sessions", agentInstancesPath + "/approvals", agentInstancesPath + "/capabilities":
		return method == http.MethodGet
	}
	if path == agentInstancesPath+"/import" {
		return method == http.MethodPost
	}
	if !strings.HasPrefix(path, agentInstancesPath+"/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, agentInstancesPath), "/")
	for _, part := range parts[1:] {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	if method == http.MethodPost && len(parts) == 3 && parts[2] == "messages" {
		return true
	}
	// No wildcard tails: a scoped token cannot acquire future admin endpoints.
	for _, want := range instanceRoutePatterns()[method] {
		if slices.EqualFunc(want, parts, func(want, part string) bool {
			return want == part || strings.HasPrefix(want, "{")
		}) {
			return true
		}
	}
	return false
}

// instanceRoutePatterns are the paths of an instance's routes, split by method.
var instanceRoutePatterns = sync.OnceValue(func() map[string][][]string {
	patterns := map[string][][]string{}
	for _, routes := range []map[string]http.HandlerFunc{instanceObservationRoutes(&Server{}), toolPolicyRoutes(&Server{})} {
		for route := range routes {
			method, path, _ := strings.Cut(route, " ")
			patterns[method] = append(patterns[method], strings.Split(path, "/"))
		}
	}
	return patterns
})

func (s *Server) registerInstanceRoutes(routes map[string]http.HandlerFunc, prefix string) {
	routes["GET "+prefix+"/instances"] = s.handleInstanceList
	routes["POST "+prefix+"/instances"] = s.handleInstanceEnsure
	routes["POST "+prefix+"/instances/{id}/messages"] = s.handleInstanceSend
	for pattern, handler := range instanceObservationRoutes(s) {
		method, path, _ := strings.Cut(pattern, " ")
		routes[method+" "+prefix+"/instances"+path] = s.instanceRoute(path, handler)
	}
}

// instanceRoute lets only the owner of the instance reach a handler, and checks
// the credential again after a slow body.
func (s *Server) instanceRoute(path string, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		owner, ok := s.instanceOwner(w, r)
		if !ok {
			return
		}
		if err := s.conversations.AuthorizeSession(owner, r.PathValue("id")); err != nil {
			conversationError(w, err)
			return
		}
		// Multipart uploads apply their own bounded read and credential fence.
		if !methodIsSafe(r.Method) && owner.Kind == "app" && path != "/{id}/files" {
			token := strings.TrimSpace(r.Header.Get(appTokenHeader))
			limit := int64(4096)
			if strings.Contains(path, "/schedules") {
				limit = 256 << 10
			}
			if path == "/{id}/queue" {
				limit = 2 << 20
			}
			if path == "/{id}/memory/record" {
				limit = 128 << 10
			}
			if strings.Contains(path, "/questions/") {
				limit = 64 << 10
			}
			if path == "/{id}/tools" {
				limit = maxToolPolicyBody
			}
			if strings.Contains(path, "/approvals/") {
				limit = maxApprovalBody
			}
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
			if err != nil {
				jsonErr(w, err.Error(), http.StatusBadRequest)
				return
			}
			if !s.instanceCredentialCurrent(w, r, owner, token) {
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		handler(w, r)
	}
}

func (s *Server) handleInstanceMemory(w http.ResponseWriter, r *http.Request) {
	value, err := s.conversations.MemoryStatus(r.Context(), r.PathValue("id"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, value)
}

func (s *Server) handleInstanceList(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	instances, err := s.conversations.ListInstances(owner)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, map[string]interface{}{"instances": instances})
}

func (s *Server) handleInstanceEnsure(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	var spec agent.InstanceSpec
	if err := decodeStrictJSONBody(w, r, 4096, &spec); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	instance, err := s.conversations.EnsureInstance(r.Context(), owner, spec)
	if err != nil {
		conversationError(w, err)
		return
	}
	if owner == agent.MainAgentOwner() && spec.Key == "main" {
		s.conversationPresentationMu.Lock()
		if s.conversations.AuthorizeSession(owner, instance.ID) == nil {
			s.defaultAgentInstance = instance.ID
		}
		s.conversationPresentationMu.Unlock()
	}
	status := http.StatusCreated
	if instance.Replayed {
		status = http.StatusOK
	}
	jsonStatus(w, status, instance)
}

func (s *Server) handleInstanceSend(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	if err := s.conversations.AuthorizeSession(owner, r.PathValue("id")); err != nil {
		conversationError(w, err)
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	var request agent.SendRequest
	if err := decodeStrictJSONBody(w, r, 2<<20, &request); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	receipt, err := s.conversations.StartInstance(owner, r.PathValue("id"), request)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonStatus(w, http.StatusAccepted, receipt)
}
