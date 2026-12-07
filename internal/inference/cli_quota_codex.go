// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"encoding/json"

	"github.com/quardexus/agentkit/codexapp"
)

// A turn/start RPC error proves rejection only if no active-turn notification
// contradicted it. Historical account/thread initialization may precede it.
func codexQuotaBootstrapOnly(events []codexapp.Notification, id string) bool {
	for _, event := range events {
		var params struct {
			ThreadID string `json:"threadId"`
			Thread   struct {
				ID string `json:"id"`
			} `json:"thread"`
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		}
		if json.Unmarshal(event.Params, &params) != nil {
			return false
		}
		switch event.Method {
		case "thread/started":
			if params.Thread.ID != id {
				return false
			}
		case "thread/status/changed":
			if params.ThreadID != id || params.Status.Type != "idle" {
				return false
			}
		case "account/rateLimits/updated":
		default:
			return false
		}
	}
	return true
}
