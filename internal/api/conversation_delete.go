// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"errors"
	"net/http"

	"github.com/quardexus/multidex/internal/agent"
)

func (s *Server) handleConversationDeleteAll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Confirm bool `json:"confirm"`
	}
	if err := decodeStrictJSONBody(w, r, 1024, &body); err != nil || !body.Confirm {
		conversationError(w, &agent.Error{Code: "invalid", Detail: "explicit history deletion confirmation is required"})
		return
	}
	ids, err := s.conversations.HistoryIDsOwner(agent.MainAgentOwner())
	if err != nil {
		conversationError(w, err)
		return
	}
	deleted := []string{}
	type retainedSession struct {
		ID     string `json:"id"`
		Code   string `json:"code"`
		Detail string `json:"error"`
	}
	retained := []retainedSession{}
	for _, id := range ids {
		if r.Context().Err() != nil {
			break
		}
		if result, err := s.deleteConversation(id); err != nil {
			if result.Deleted {
				deleted = append(deleted, id)
			}
			var failure *agent.Error
			code := "internal"
			if errors.As(err, &failure) {
				code = failure.Code
			}
			if code == "not_found" {
				deleted = append(deleted, id)
				continue
			}
			retained = append(retained, retainedSession{ID: id, Code: code, Detail: err.Error()})
		} else {
			deleted = append(deleted, id)
		}
	}
	s.conversationPresentationMu.Lock()
	for _, id := range deleted {
		if s.conversationPresentation != nil && s.conversationPresentation.SessionID == id {
			s.conversationPresentation = nil
		}
		if s.defaultAgentInstance == id {
			s.defaultAgentInstance = ""
		}
	}
	if len(deleted) > 0 {
		s.bus.Publish(conversationChangedEvent, map[string]interface{}{"deleted_sessions": deleted})
	}
	s.conversationPresentationMu.Unlock()
	jsonOK(w, map[string]interface{}{"deleted_sessions": deleted, "retained": retained})
}

func (s *Server) deleteConversation(id string) (agent.SessionDeletion, error) {
	result, err := s.deleteConversationHistory(id)
	if result.Deleted {
		// Its build artifacts belong to nothing else; other owners keep theirs.
		s.discardConversationArtifacts(id)
	}
	return result, err
}

func (s *Server) deleteConversationHistory(id string) (agent.SessionDeletion, error) {
	if s.agentSchedules == nil {
		return agent.SessionDeletion{}, &agent.Error{Code: "storage", Detail: "scheduler is unavailable; deletion cannot verify that this conversation has no scheduled work"}
	}
	c := s.agentSchedules
	c.mu.Lock()
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			c.mu.Unlock()
		}
	}
	defer unlock()
	if c.closed {
		return agent.SessionDeletion{}, &agent.Error{Code: "closed", Detail: "scheduler is closed"}
	}
	for _, job := range c.jobs {
		if job.SessionID == id {
			return agent.SessionDeletion{}, &agent.Error{Code: "conflict", Detail: "conversation has saved scheduled tasks; delete its schedules before deleting history"}
		}
	}
	// Schedule creation validates the owner while holding this same mutex.
	// A due occurrence already claimed either wins service admission first
	// (and blocks deletion as busy) or receives not_found after the marker.
	// Release the scheduler lock once the durable marker is written, before
	// disk and Smart Memory purge IO runs.
	return s.conversations.DeleteSessionAfterCommit(id, unlock)
}

func (s *Server) handleConversationDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	result, err := s.deleteConversation(id)
	if err != nil && !result.Deleted {
		conversationError(w, err)
		return
	}
	s.conversationPresentationMu.Lock()
	if s.conversationPresentation != nil && s.conversationPresentation.SessionID == id {
		s.conversationPresentation = nil
	}
	if s.defaultAgentInstance == id {
		s.defaultAgentInstance = ""
	}
	// The presentation mutex orders explicit opening and deletion events across
	// windows. A later opening also checks that its target still exists.
	s.bus.Publish(conversationChangedEvent, result)
	s.conversationPresentationMu.Unlock()
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, result)
}
