// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"github.com/quardexus/multidex/internal/agent"
	"net/http"
)

func (s *Server) handleConversationQuotaSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		settings, err := s.conversations.GetQuotaSettings(r.PathValue("id"))
		if err != nil {
			conversationError(w, err)
			return
		}
		jsonOK(w, settings)
		return
	}
	var request agent.QuotaSettingsUpdate
	if err := decodeStrictJSONBody(w, r, 2048, &request); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	settings, err := s.conversations.SetQuotaSettings(r.Context(), r.PathValue("id"), request)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, settings)
}
