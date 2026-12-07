// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"net/http"
	"strconv"

	"github.com/quardexus/multidex/internal/agent"
)

func conversationArchivePrefix(r *http.Request) (uint64, int64, error) {
	seq, err := strconv.ParseUint(r.URL.Query().Get("seq"), 10, 64)
	if err != nil || seq == 0 {
		return 0, 0, &agent.Error{Code: "invalid", Detail: "positive seq is required"}
	}
	size, err := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64)
	if err != nil || size <= 0 {
		return 0, 0, &agent.Error{Code: "invalid", Detail: "positive bytes is required"}
	}
	return seq, size, nil
}

func (s *Server) handleCompletionList(w http.ResponseWriter, r *http.Request) {
	limit, err := conversationLimit(r, "limit", 50, 100)
	if err != nil {
		conversationError(w, err)
		return
	}
	page, err := s.conversations.ListCompletions(r.PathValue("id"), r.URL.Query().Get("after"), limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, page)
}
func (s *Server) handleCompletionGet(w http.ResponseWriter, r *http.Request) {
	prefix, err := s.conversations.GetCompletion(r.PathValue("id"), r.PathValue("call"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, prefix)
}
func (s *Server) handleCompletionText(w http.ResponseWriter, r *http.Request) {
	seq, size, err := conversationArchivePrefix(r)
	if err != nil {
		conversationError(w, err)
		return
	}
	var offset int64
	if value := r.URL.Query().Get("offset"); value != "" {
		offset, err = strconv.ParseInt(value, 10, 64)
		if err != nil || offset < 0 {
			conversationError(w, &agent.Error{Code: "invalid", Detail: "invalid offset"})
			return
		}
	}
	limit, err := conversationLimit(r, "limit", 2048, 4096)
	if err != nil {
		conversationError(w, err)
		return
	}
	part, err := s.conversations.ReadCompletion(r.PathValue("id"), r.PathValue("call"), r.URL.Query().Get("field"), seq, size, offset, limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, part)
}
func (s *Server) handleCompletionSearch(w http.ResponseWriter, r *http.Request) {
	seq, size, err := conversationArchivePrefix(r)
	if err != nil {
		conversationError(w, err)
		return
	}
	limit, err := conversationLimit(r, "limit", 10, 20)
	if err != nil {
		conversationError(w, err)
		return
	}
	scanBytes, err := conversationLimit(r, "scan_bytes", 256<<10, 1<<20)
	if err != nil {
		conversationError(w, err)
		return
	}
	query := r.URL.Query()
	result, err := s.conversations.SearchCompletion(r.PathValue("id"), r.PathValue("call"), query.Get("field"), query.Get("q"), query.Get("cursor"), seq, size, limit, scanBytes)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, result)
}
