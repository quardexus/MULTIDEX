// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"net/http"

	"github.com/quardexus/multidex/internal/agent"
)

// Observing status never admits a memory worker. Preference changes go through
// the controller's admission fence and the existing protected provider store.
const memoryAutosearchRemoved = "Automatic memory lookup was removed: the agent decides when to search or record memory."

func (s *Server) handleConversationMemory(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("session_id")
	if r.Method == http.MethodGet {
		value, err := s.conversations.MemoryStatus(r.Context(), id)
		if err != nil {
			conversationError(w, err)
			return
		}
		jsonOK(w, value)
		return
	}
	var body struct {
		Enabled         *bool `json:"enabled"`
		Autosearch      *bool `json:"autosearch"`
		SelfImprovement *bool `json:"self_improvement"`
	}
	if err := decodeStrictJSONBody(w, r, 1024, &body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	set := 0
	for _, field := range []*bool{body.Enabled, body.Autosearch, body.SelfImprovement} {
		if field != nil {
			set++
		}
	}
	if set != 1 {
		jsonErr(w, "exactly one of enabled, autosearch or self_improvement is required", http.StatusBadRequest)
		return
	}
	var value agent.MemoryStatus
	var err error
	if body.SelfImprovement != nil {
		value, err = s.conversations.SetMemorySelfImprovement(r.Context(), id, *body.SelfImprovement)
	} else if body.Autosearch != nil {
		// The mode is gone; an older client learns that instead of an error.
		if value, err = s.conversations.MemoryStatus(r.Context(), id); err == nil {
			value.Notice = memoryAutosearchRemoved
		}
	} else {
		value, err = s.conversations.SetMemoryEnabled(r.Context(), id, *body.Enabled)
	}
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, value)
}

func (s *Server) handleConversationMemoryRoute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
		Model    string `json:"model,omitempty"`
	}
	if err := decodeStrictJSONBody(w, r, 2048, &body); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	value, err := s.conversations.SetMemoryRoute(r.Context(), r.PathValue("id"), body.Provider, body.Model)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, value)
}
