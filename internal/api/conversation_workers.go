// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import "net/http"

// These observation routes never create, resume or cancel a worker. Admissions
// use the parent's durable typed tool intent and exact active turn ownership.
func (s *Server) handleWorkerList(w http.ResponseWriter, r *http.Request) {
	limit, err := conversationLimit(r, "limit", 20, 100)
	if err != nil {
		conversationError(w, err)
		return
	}
	jobs, err := s.conversations.ListJobs(r.PathValue("id"), limit)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, map[string]interface{}{"jobs": jobs})
}

func (s *Server) handleWorkerGet(w http.ResponseWriter, r *http.Request) {
	job, err := s.conversations.GetJob(r.PathValue("id"), r.PathValue("job"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, job)
}

func (s *Server) handleWorkerStop(w http.ResponseWriter, r *http.Request) {
	job, err := s.conversations.StopJob(r.PathValue("id"), r.PathValue("job"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, job)
}
