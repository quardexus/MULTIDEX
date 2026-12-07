// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"io"
	"net/http"

	"github.com/quardexus/multidex/internal/agent"
)

func (s *Server) handleConversationFlowConfig(w http.ResponseWriter, r *http.Request) {
	if !allowFlowEditorOrigin(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		config, err := s.conversations.FlowConfig()
		if err != nil {
			conversationError(w, err)
			return
		}
		jsonOK(w, config)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 512<<10))
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	request, err := agent.ParseFlowConfigUpdate(raw)
	if err != nil {
		conversationError(w, err)
		return
	}
	config, err := s.conversations.UpdateFlowConfig(request)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, config)
}
