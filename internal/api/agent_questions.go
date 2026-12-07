// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"net/http"

	"github.com/quardexus/multidex/internal/agent"
)

func (s *Server) handleAgentQuestionList(w http.ResponseWriter, r *http.Request) {
	value, err := s.conversations.Questions(r.PathValue("id"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, value)
}

func (s *Server) handleAgentQuestionGet(w http.ResponseWriter, r *http.Request) {
	value, err := s.conversations.Question(r.PathValue("id"), r.PathValue("question"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, value)
}

func (s *Server) handleAgentQuestionAnswer(w http.ResponseWriter, r *http.Request) {
	var input agent.QuestionResponse
	if err := decodeStrictJSONBody(w, r, 64<<10, &input); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	value, err := s.conversations.AnswerQuestion(r.PathValue("id"), r.PathValue("question"), input)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, value)
}
