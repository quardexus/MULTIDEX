// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/hex"
	"encoding/json"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
)

func (s *Server) agentAppsBuildStatus(ctx context.Context, workspace *appbuild.Workspace, scope agent.CallScope, args map[string]interface{}, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	if scope.Mode != "tools/8" {
		return agentToolFailure("unsupported_mode", "build status requires tools/8")
	}
	if workspace == nil || commit == nil || scope.SessionID == "" {
		return agentToolFailure("host_unavailable", "an owner-scoped build workspace is required")
	}
	id, ok := args["operation_id"].(string)
	decoded, err := hex.DecodeString(id)
	if !ok || len(args) != 1 || err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != id {
		return agentToolFailure("invalid_args", "operation_id must be the exact issued lowercase 32-character build operation ID")
	}
	if err := ctx.Err(); err != nil {
		return agentToolFailure("cancelled", err.Error())
	}
	encoded, _ := json.Marshal(args)
	callID := agentArtifactID(scope)
	if err := commit(agent.ToolIntent{CallID: callID, Capability: "apps.build_status", Args: encoded, Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error())
	}
	status, err := workspace.ContainerBuildStatus(ctx, scope.SessionID, id)
	if err != nil {
		receipt := agentToolFailure("build_status_unavailable", err.Error())
		receipt.CallID = callID
		if status.OperationID != "" {
			receipt.Result = agentToolResult(status).Result
		}
		return receipt
	}
	receipt := agentToolResult(status)
	receipt.CallID = callID
	return receipt
}
