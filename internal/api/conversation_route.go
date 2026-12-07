// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"net/http"

	"github.com/quardexus/multidex/internal/agent"
)

func (s *Server) handleConversationRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		route, err := s.conversations.GetComposerRoute(r.PathValue("id"))
		if err != nil {
			conversationError(w, err)
			return
		}
		jsonOK(w, route)
		return
	}
	var request agent.ComposerRouteUpdate
	if err := decodeStrictJSONBody(w, r, 2048, &request); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	route, err := s.conversations.SetComposerRoute(r.Context(), r.PathValue("id"), request)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, route)
}
