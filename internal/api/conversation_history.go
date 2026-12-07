// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"github.com/quardexus/multidex/internal/agent"
	"net/http"
	"strconv"
)

func (s *Server) handleHistorySearch(w http.ResponseWriter, r *http.Request) {
	limit, err := conversationLimit(r, "limit", 10, 20)
	if err != nil {
		conversationError(w, err)
		return
	}
	query := r.URL.Query()
	scope, err := s.conversations.HistoryScopeForTurn(r.PathValue("id"), query.Get("turn"))
	if err != nil {
		conversationError(w, err)
		return
	}
	result, err := s.conversations.SearchHistory(r.PathValue("id"), scope, query.Get("q"), query.Get("cursor"), limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, result)
}

func (s *Server) handleHistoryRead(w http.ResponseWriter, r *http.Request) {
	limit, err := conversationLimit(r, "limit", 2048, 4096)
	if err != nil {
		conversationError(w, err)
		return
	}
	query := r.URL.Query()
	var offset int64
	if value := query.Get("offset"); value != "" {
		offset, err = strconv.ParseInt(value, 10, 64)
		if err != nil || offset < 0 {
			conversationError(w, &agent.Error{Code: "invalid", Detail: "invalid offset"})
			return
		}
	}
	scope, err := s.conversations.HistoryScopeForTurn(r.PathValue("id"), query.Get("turn"))
	if err != nil {
		conversationError(w, err)
		return
	}
	result, err := s.conversations.ReadHistory(r.PathValue("id"), scope, query.Get("ref"), offset, limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, result)
}
