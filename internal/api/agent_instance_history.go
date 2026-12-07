// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"net/http"
	"strings"
)

// History uses the same compact projection as the main dialog, with the owner
// fixed by the caller's credential. Each returned ID is one independent dialog.
func (s *Server) handleInstanceHistory(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	if s.conversations == nil {
		jsonErr(w, "conversation service is unavailable", http.StatusServiceUnavailable)
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	limit, err := conversationLimit(r, "limit", 100, 200)
	if err != nil {
		conversationError(w, err)
		return
	}
	sessions, err := s.conversations.ListOwner(owner, limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	jsonOK(w, map[string]any{"sessions": sessions})
}
