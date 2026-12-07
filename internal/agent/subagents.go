// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import "github.com/quardexus/multidex/internal/agent/subagents"

func ownAgentTurn(turn Turn) bool {
	return subagents.ProviderMode(executionRoute(turn).Provider) == subagents.Own
}
