// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"github.com/quardexus/multidex/internal/agent"
	"io"
	"net/http"
	"strconv"
)

func (s *Server) handleConversationFlowDraft(w http.ResponseWriter, r *http.Request) {
	if !allowFlowEditorOrigin(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		revision, err := strconv.ParseUint(r.URL.Query().Get("revision"), 10, 64)
		if err != nil {
			jsonErr(w, "invalid profile revision", http.StatusBadRequest)
			return
		}
		draft, err := s.conversations.GetFlowDraft(agent.FlowRef{ID: r.URL.Query().Get("profile"), Revision: revision})
		if err != nil {
			conversationError(w, err)
			return
		}
		jsonOK(w, draft)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, (1<<20)+4096))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	request, err := agent.ParseFlowDraftUpdate(raw)
	if err != nil {
		conversationError(w, err)
		return
	}
	draft, err := s.conversations.UpdateFlowDraft(request)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, draft)
}

func (s *Server) handleConversationFlowLegacy(w http.ResponseWriter, r *http.Request) {
	if !allowFlowEditorOrigin(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	legacy, err := s.conversations.LegacyFlowDraft()
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, legacy)
}
