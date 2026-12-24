// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"io"
	"net/http"
)

func (s *Server) handleAgentProviderVisibility(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    string `json:"id"`
		Shown *bool  `json:"shown"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF || req.Shown == nil {
		jsonErr(w, "Expected id and shown", http.StatusBadRequest)
		return
	}
	hidden, err := s.providers.Store().SetProviderShown(req.ID, *req.Shown)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	jsonOK(w, map[string]interface{}{"hidden_providers": append([]string{}, hidden...)})
}
