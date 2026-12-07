// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import "github.com/quardexus/multidex/internal/agent"

// Release and development builds share the same host. Existing conversations
// retain their pinned mode and instructions; only new sessions use tools/8.
func newConversationToolHost(s *Server) (agent.ToolHost, string) {
	host := newAgentDevelopmentToolHost(s)
	if host == nil {
		return nil, ""
	}
	return host, "tools/8"
}
