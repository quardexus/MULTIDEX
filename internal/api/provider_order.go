// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/quardexus/multidex/internal/inference"
)

func (s *Server) handleAgentProviderOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs         []string `json:"ids"`
		ExpectedIDs []string `json:"expected_ids"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF || req.IDs == nil || req.ExpectedIDs == nil {
		jsonErr(w, "Expected ids and expected_ids arrays", http.StatusBadRequest)
		return
	}
	if err := s.providers.Store().ReorderProviders(req.IDs, req.ExpectedIDs); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, inference.ErrProviderOrderChanged) {
			status = http.StatusConflict
		}
		jsonErr(w, err.Error(), status)
		return
	}
	jsonOK(w, map[string]interface{}{"status": "saved", "ids": req.IDs})
}
