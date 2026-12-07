// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"fmt"
)

func isContextTool(name string) bool { return name == "context.status" || name == "context.optimize" }

func (s *Service) prepareContextTool(scope CallScope, raw json.RawMessage) (PreparedOptimization, error) {
	var request OptimizationRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return PreparedOptimization{}, err
	}
	return s.PrepareOptimization(scope, request)
}

func (s *Service) callContextTool(ctx context.Context, scope CallScope, name string, prepared *PreparedOptimization) (json.RawMessage, error) {
	if name == "context.status" {
		value, err := s.GetContextStatus(scope.SessionID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(value)
	}
	if name != "context.optimize" || prepared == nil {
		return nil, fmt.Errorf("context optimization input was not prepared")
	}
	value, err := s.OptimizeContext(ctx, scope, *prepared)
	if err != nil {
		return nil, err
	}
	return contextOptimizationReceipt(scope, value)
}

func contextOptimizationReceipt(scope CallScope, value ContextOptimizationView) (json.RawMessage, error) {
	// The summary is already in the newly assembled context and observation
	// endpoint. Keep activation receipts small enough to retain exact provenance
	// in the ordinary step view instead of duplicating a large worker output.
	result := map[string]interface{}{
		"request_id": value.RequestID, "state": value.State, "reason": value.Reason, "replayed": value.Replayed,
		"parent_session_id": scope.SessionID, "parent_turn_id": scope.TurnID, "parent_step_id": scope.StepID,
		"durable": value.Durable,
	}
	if job := value.Job; job != nil {
		result["parent_session_id"], result["parent_turn_id"], result["parent_step_id"] = job.ParentSessionID, job.ParentTurnID, job.ParentStepID
		result["job_id"], result["provider"], result["model"], result["child"] = job.ID, job.Provider, job.Model, job.Child
		result["durable"] = value.Durable && job.Durable && job.Result.Durable
	}
	if cp := value.Checkpoint; cp != nil {
		result["checkpoint"] = map[string]interface{}{"id": cp.ID, "sha256": cp.SHA256, "through_turn": cp.ThroughTurn,
			"summary_sha256": cp.SummarySHA256, "worker_job_id": cp.WorkerJobID}
	}
	return json.Marshal(result)
}
