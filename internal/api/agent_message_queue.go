// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"net/http"

	"github.com/quardexus/multidex/internal/agent"
)

func (s *Server) handleAgentQueueList(w http.ResponseWriter, r *http.Request) {
	view, err := s.conversations.QueuedMessages(r.PathValue("id"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, view)
}

func (s *Server) handleAgentQueueCreate(w http.ResponseWriter, r *http.Request) {
	var input agent.SendRequest
	if err := decodeStrictJSONBody(w, r, 2<<20, &input); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	item, err := s.conversations.QueueMessage(r.PathValue("id"), input)
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonStatus(w, http.StatusAccepted, item)
}

func (s *Server) handleAgentQueueCancel(w http.ResponseWriter, r *http.Request) {
	item, err := s.conversations.CancelQueuedMessage(r.PathValue("id"), r.PathValue("request"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, item)
}

func (s *Server) handleAgentQueueSteer(w http.ResponseWriter, r *http.Request) {
	var input struct{}
	if err := decodeStrictJSONBody(w, r, 4096, &input); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	item, err := s.conversations.SteerQueuedMessage(r.PathValue("id"), r.PathValue("request"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, item)
}
