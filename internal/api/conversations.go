// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
)

const conversationChangedEvent = "agent_session_changed"
const conversationSystem = "You are Multidex, a helpful assistant. Answer the user's request directly and accurately. Be honest about uncertainty and capabilities. Do not invent facts or completed actions."

type conversationPresentation struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id,omitempty"`
}

// WithConversationDirectory gives embedders an explicit durable conversation root.
// An empty path retains the installation's regular multistor location.
func WithConversationDirectory(directory string) ServerOption {
	return func(s *Server) { s.conversationDirectory = directory }
}

func (s *Server) initConversations() {
	if s.agentSchedules != nil {
		s.agentSchedules.Close()
		s.agentSchedules = nil
	}
	root := filepath.Join(s.baseDir, "multistor")
	if s.portableAppsRoot != "" {
		root = filepath.Dir(s.portableAppsRoot)
	}
	directory := s.conversationDirectory
	if directory == "" {
		directory = filepath.Join(root, "agent-conversations")
	}
	toolHost, toolMode := newConversationToolHost(s)
	system := conversationSystem
	if toolHost == nil {
		system += " No application tools are available in this conversation."
	}
	service, err := agent.New(agent.Deps{
		Directory:               directory,
		ArchiveMaintenanceReady: s.archiveMaintenanceReady,
		NativeWorkspaceRoot:     filepath.Join(root, "runtime", "native-cli"),
		NativeArchives:          s.providers.OpenNativeArchive,
		MemoryPreference:        s.providers.Store(),
		ResultReviewPreference:  s.providers.Store(),
		EnableFlowConfig:        true,
		LegacyFlowDraftPath:     filepath.Join(s.securityDir, "agent-flow-draft.json"),
		LegacyDirectories:       []string{filepath.Join(root, "session"), filepath.Join(s.baseDir, "agent-sessions")},
		System:                  system, Completer: s.providers,
		Tools: toolHost, ToolMode: toolMode,
		Publish: func(event agent.Event) { s.bus.Publish(conversationChangedEvent, event) },
		// Internal service sessions are written only while the diagnostic debug
		// port is open; toggling it affects sessions created afterwards.
		PersistServiceSessions: s.debugOpen.Load,
		WorkspaceSummary:       s.agentWorkspaceSummary,
	})
	s.conversations, s.conversationError = service, err
	if err == nil {
		instance, ensureErr := service.EnsureInstanceHeader(context.Background(), agent.MainAgentOwner(), agent.InstanceSpec{Key: "main"})
		if ensureErr != nil {
			log.Printf("Default agent instance unavailable: %v", ensureErr)
		} else {
			s.defaultAgentInstance = instance.ID
		}
	}
	if err != nil {
		log.Printf("Conversation storage unavailable: %v", err)
	} else {
		s.agentSchedules, err = openAgentSchedules(filepath.Join(directory, "schedules.json"), service, s.applicationInstalled)
		if err != nil {
			log.Printf("Agent scheduler unavailable: %v", err)
		}
		service.ResumeQuotaWaits()
		service.ResumeQueuedMessages()
	}
}

func (s *Server) registerConversationRoutes(mux *http.ServeMux, prefix string) {
	routes := map[string]http.HandlerFunc{
		"GET " + prefix + "/flow/config":                       s.handleConversationFlowConfig,
		"PUT " + prefix + "/flow/config":                       s.handleConversationFlowConfig,
		"OPTIONS " + prefix + "/flow/config":                   s.handleFlowEditorOptions,
		"GET " + prefix + "/flow/draft":                        s.handleConversationFlowDraft,
		"PUT " + prefix + "/flow/draft":                        s.handleConversationFlowDraft,
		"OPTIONS " + prefix + "/flow/draft":                    s.handleFlowEditorOptions,
		"GET " + prefix + "/flow/draft/legacy":                 s.handleConversationFlowLegacy,
		"GET " + prefix + "/memory":                            s.handleConversationMemory,
		"GET " + prefix + "/result-review":                     s.handleResultReviewPreference,
		"PUT " + prefix + "/result-review":                     s.handleResultReviewPreference,
		"PUT " + prefix + "/memory":                            s.handleConversationMemory,
		"PUT " + prefix + "/sessions/{id}/memory/route":        s.handleConversationMemoryRoute,
		"GET " + prefix + "/sessions":                          s.handleConversationList,
		"POST " + prefix + "/sessions":                         s.handleConversationCreate,
		"DELETE " + prefix + "/sessions":                       s.handleConversationDeleteAll,
		"GET " + prefix + "/sessions/{id}":                     s.handleConversationGet,
		"DELETE " + prefix + "/sessions/{id}":                  s.handleConversationDelete,
		"POST " + prefix + "/sessions/{id}/messages":           s.handleConversationSend,
		"GET " + prefix + "/sessions/{id}/requests/{request}":  s.handleConversationRequest,
		"POST " + prefix + "/sessions/{id}/turns/{turn}/stop":  s.handleConversationStop,
		"GET " + prefix + "/sessions/{id}/turns/{turn}/text":   s.handleConversationText,
		"GET " + prefix + "/sessions/{id}/calls":               s.handleCompletionList,
		"GET " + prefix + "/sessions/{id}/calls/{call}":        s.handleCompletionGet,
		"GET " + prefix + "/sessions/{id}/calls/{call}/text":   s.handleCompletionText,
		"GET " + prefix + "/sessions/{id}/calls/{call}/search": s.handleCompletionSearch,
		"GET " + prefix + "/sessions/{id}/history/search":      s.handleHistorySearch,
		"GET " + prefix + "/sessions/{id}/history/read":        s.handleHistoryRead,
		"GET " + prefix + "/sessions/{id}/jobs":                s.handleWorkerList,
		"GET " + prefix + "/sessions/{id}/jobs/{job}":          s.handleWorkerGet,
		"GET " + prefix + "/sessions/{id}/context":             s.handleConversationContext,
	}
	for pattern, handler := range agentWorkspaceRoutes(s) {
		pair := strings.SplitN(pattern, " ", 2)
		routes[pair[0]+" "+prefix+"/sessions"+pair[1]] = handler
	}
	s.registerInstanceRoutes(routes, prefix)
	for pattern, handler := range routes {
		routes[pattern] = s.withConversations(handler)
	}
	// Discovery is independent of conversation storage availability.
	s.registerAgentCatalogRoutes(routes, prefix)
	registerProviderMethods(mux, routes)
	s.registerNativeConversationRoutes(mux, prefix)
	// Register this exact GET without a methodless fallback, which would
	// conflict with the method-qualified /instances/{id} wildcard.
	mux.HandleFunc("GET "+prefix+"/instances/history", s.handleInstanceHistory)
}

// withConversations answers for a conversation service that could not start.
func (s *Server) withConversations(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.conversations == nil {
			detail := "Conversation service is unavailable"
			if s.conversationError != nil {
				detail = s.conversationError.Error()
			}
			jsonStatus(w, http.StatusServiceUnavailable, map[string]interface{}{"code": "storage", "error": detail})
			return
		}
		handler(w, r)
	}
}

func conversationError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var failure *agent.Error
	if errors.As(err, &failure) {
		switch failure.Code {
		case "invalid":
			status = http.StatusBadRequest
		case "too_large":
			status = http.StatusRequestEntityTooLarge
		case "binary_file":
			status = http.StatusUnsupportedMediaType
		case "not_found":
			status = http.StatusNotFound
		case "busy", "conflict", "read_only":
			status = http.StatusConflict
		case "capability_unsupported", "unsupported_attachment", "steer_unavailable", "steer_route_mismatch", "steer_effort_unavailable":
			status = http.StatusConflict
		case "storage", "closed", "policy_unavailable":
			status = http.StatusServiceUnavailable
		}
		jsonStatus(w, status, failure)
		return
	}
	jsonStatus(w, status, map[string]interface{}{"code": "internal", "error": err.Error()})
}

func conversationLimit(r *http.Request, name string, fallback, max int) (int, error) {
	value := r.URL.Query().Get(name)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 || n > max {
		return 0, &agent.Error{Code: "invalid", Detail: "invalid " + name}
	}
	return n, nil
}

func (s *Server) handleConversationList(w http.ResponseWriter, r *http.Request) {
	limit, err := conversationLimit(r, "limit", 100, 200)
	if err != nil {
		conversationError(w, err)
		return
	}
	if limit == 0 {
		limit = 100
	}
	page, err := s.conversations.ListOwnerPage(agent.MainAgentOwner(), limit, r.URL.Query().Get("cursor"))
	if err != nil {
		conversationError(w, err)
		return
	}
	s.conversationPresentationMu.Lock()
	presentation := s.conversationPresentation
	defaultInstance := s.defaultAgentInstance
	s.conversationPresentationMu.Unlock()
	if presentation != nil {
		if owner, ownerErr := s.conversations.SessionOwner(presentation.SessionID); ownerErr != nil || owner != agent.MainAgentOwner() {
			presentation = nil
		}
	}
	shown := make([]string, 0, len(page.Sessions))
	for _, session := range page.Sessions {
		shown = append(shown, session.ID)
	}
	s.conversations.LearnThinking(shown)
	jsonOK(w, map[string]interface{}{"sessions": page.Sessions, "total": page.Total, "next_cursor": page.NextCursor, "presentation": presentation, "default_instance_id": defaultInstance})
}

func (s *Server) presentConversation(sessionID, turnID string, revision uint64) {
	presentation := &conversationPresentation{ID: sessionID + ":" + turnID, SessionID: sessionID, TurnID: turnID}
	s.conversationPresentationMu.Lock()
	defer s.conversationPresentationMu.Unlock()
	if owner, err := s.conversations.SessionOwner(sessionID); err != nil || owner != agent.MainAgentOwner() {
		return
	}
	s.conversationPresentation = presentation
	s.bus.Publish(conversationChangedEvent, map[string]interface{}{"session_id": sessionID, "turn_id": turnID, "revision": revision, "presentation": presentation})
}

func (s *Server) handleConversationCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Present    *bool                          `json:"present,omitempty"`
		Flow       *agent.FlowRef                 `json:"flow,omitempty"`
		EditTarget *conversationEditTargetRequest `json:"edit_target,omitempty"`
	}
	if err := decodeStrictJSONBody(w, r, 2048, &body); err != nil && !errors.Is(err, io.EOF) {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	var prepare func(context.Context, string) (agent.SessionPreparation, error)
	if body.EditTarget != nil {
		request := *body.EditTarget
		if !moduleNameRe.MatchString(request.App) || len(request.App) > 128 || !moduleVersionRe.MatchString(request.Version) || len(request.Version) > 128 || !validArchivedChannel(request.Channel) {
			conversationError(w, &agent.Error{Code: "invalid", Detail: "edit_target requires an exact app alias and archived version"})
			return
		}
		prepare = func(ctx context.Context, sessionID string) (agent.SessionPreparation, error) {
			return s.prepareConversationEditTarget(ctx, sessionID, request)
		}
	}
	snapshot, err := s.conversations.CreatePrepared(r.Context(), body.Flow, prepare)
	if err != nil {
		conversationError(w, err)
		return
	}
	if body.Present == nil || *body.Present {
		s.presentConversation(snapshot.ID, "", snapshot.Revision)
	} else {
		// Background creation changes history without requesting focus or
		// adopting this conversation in the management UI.
		s.bus.Publish(conversationChangedEvent, agent.Event{SessionID: snapshot.ID, Revision: snapshot.Revision})
	}
	jsonStatus(w, http.StatusCreated, snapshot)
}

func (s *Server) handleConversationGet(w http.ResponseWriter, r *http.Request) {
	limit, err := conversationLimit(r, "limit", agent.OpenedTurns, 200)
	if err != nil {
		conversationError(w, err)
		return
	}
	var before uint64
	if value := r.URL.Query().Get("before"); value != "" {
		before, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			conversationError(w, &agent.Error{Code: "invalid", Detail: "invalid before"})
			return
		}
	}
	snapshot, err := s.conversations.Get(r.PathValue("id"), before, limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	snapshot.Thinking = s.conversations.Thinking(snapshot)
	jsonOK(w, snapshot)
}

func (s *Server) handleConversationSend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		agent.SendRequest
		Present *bool `json:"present,omitempty"`
	}
	if err := decodeStrictJSONBody(w, r, 2<<20, &body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	receipt, err := s.conversations.Start(r.PathValue("id"), body.SendRequest)
	if err != nil {
		conversationError(w, err)
		return
	}
	if !receipt.Replayed && (body.Present == nil || *body.Present) {
		s.presentConversation(receipt.SessionID, receipt.TurnID, receipt.Revision)
	}
	jsonStatus(w, http.StatusAccepted, receipt)
}

func (s *Server) handleConversationRequest(w http.ResponseWriter, r *http.Request) {
	receipt, err := s.conversations.FindRequest(r.PathValue("id"), r.PathValue("request"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, receipt)
}

func (s *Server) handleConversationStop(w http.ResponseWriter, r *http.Request) {
	receipt, err := s.conversations.Stop(r.PathValue("id"), r.PathValue("turn"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, receipt)
}

func (s *Server) handleConversationText(w http.ResponseWriter, r *http.Request) {
	offset, err := conversationLimit(r, "offset", 0, 1<<30)
	if err != nil {
		conversationError(w, err)
		return
	}
	limit, err := conversationLimit(r, "limit", 16384, 65536)
	if err != nil {
		conversationError(w, err)
		return
	}
	text, err := s.conversations.ReadText(r.PathValue("id"), r.PathValue("turn"), r.URL.Query().Get("field"), offset, limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, text)
}
