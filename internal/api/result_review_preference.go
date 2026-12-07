// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import "net/http"

// The global result-review preference is administrative, independently of
// Smart Memory. Saving it never admits a turn or changes a provider route.
func (s *Server) handleResultReviewPreference(w http.ResponseWriter, r *http.Request) {
	if s.providers == nil {
		jsonErr(w, "agent preferences are unavailable", http.StatusServiceUnavailable)
		return
	}
	store := s.providers.Store()
	if r.Method == http.MethodPut {
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decodeStrictJSONBody(w, r, 1024, &body); err != nil {
			jsonErr(w, err.Error(), http.StatusBadRequest)
			return
		}
		if body.Enabled == nil {
			jsonErr(w, "enabled is required", http.StatusBadRequest)
			return
		}
		if err := store.SetResultReviewEnabled(*body.Enabled); err != nil {
			jsonErr(w, "save result-review preference: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	enabled, err := store.ResultReviewEnabled()
	if err != nil {
		jsonErr(w, "read result-review preference: "+err.Error(), http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]any{"enabled": enabled})
}
