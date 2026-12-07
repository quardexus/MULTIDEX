// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent"
)

type memoryOperationResponse struct {
	Version   string                    `json:"version"`
	Operation agent.MemoryOperationView `json:"operation"`
}

func memorySubmissionError(w http.ResponseWriter, err error) {
	var typed *agent.Error
	if errors.As(err, &typed) && (typed.Code == "unavailable" || typed.Code == "exhausted") {
		jsonStatus(w, http.StatusConflict, typed)
		return
	}
	conversationError(w, err)
}

func (s *Server) handleMemoryRecordSubmission(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.conversations.AuthorizeSession(owner, id); err != nil {
		conversationError(w, err)
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil || !utf8.Valid(raw) {
		jsonErr(w, "memory submission requires a bounded UTF-8 JSON body", http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var input agent.MemorySubmissionRequest
	if err := decodeStrictJSONBody(w, r, 128<<10, &input); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	view, err := s.conversations.StartMemorySubmission(r.Context(), owner, id, input)
	if err != nil {
		memorySubmissionError(w, err)
		return
	}
	jsonStatus(w, http.StatusAccepted, memoryOperationResponse{Version: "1.0", Operation: view})
}

func (s *Server) handleMemoryOperationGet(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.conversations.AuthorizeSession(owner, id); err != nil {
		conversationError(w, err)
		return
	}
	view, err := s.conversations.GetMemoryOperation(id, r.PathValue("operation"))
	if err != nil {
		memorySubmissionError(w, err)
		return
	}
	jsonOK(w, memoryOperationResponse{Version: "1.0", Operation: view})
}

func (s *Server) handleMemorySubmissionCancel(w http.ResponseWriter, r *http.Request) {
	owner, ok := s.instanceOwner(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := s.conversations.AuthorizeSession(owner, id); err != nil {
		conversationError(w, err)
		return
	}
	token := strings.TrimSpace(r.Header.Get(appTokenHeader))
	var input struct{}
	if err := decodeStrictJSONBody(w, r, 4096, &input); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.instanceCredentialCurrent(w, r, owner, token) {
		return
	}
	view, err := s.conversations.CancelMemorySubmission(r.Context(), owner, id, r.PathValue("operation"))
	if err != nil {
		memorySubmissionError(w, err)
		return
	}
	jsonOK(w, memoryOperationResponse{Version: "1.0", Operation: view})
}
