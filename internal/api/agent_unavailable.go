// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import "net/http"

func handleAgentUnavailable(w http.ResponseWriter, r *http.Request) {
	jsonStatus(w, http.StatusServiceUnavailable, map[string]interface{}{"error": "The agent is unavailable while its runtime is being rebuilt.", "code": "agent_unavailable"})
}
