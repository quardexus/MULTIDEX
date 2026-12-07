// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import "net/http"

// Context status is observation only. Optimization is admitted through a
// parent's exact durable typed tool intent, never by opening the log or polling.
func (s *Server) handleConversationContext(w http.ResponseWriter, r *http.Request) {
	value, err := s.conversations.GetContextStatusObserved(r.Context(), r.PathValue("id"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, value)
}
