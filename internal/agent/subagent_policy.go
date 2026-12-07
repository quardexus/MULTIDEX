// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"github.com/quardexus/multidex/internal/agent/subagents"
)

func workerVersions(request WorkerRequest) (string, string) {
	if request.ToolScope == workerToolScopeAgent {
		return subagentPolicyVersion, subagentSystemVersion
	}
	return workerPolicyVersion, workerSystemVersion
}

func validWorkerPolicy(record workerRecord) bool {
	policy, system := workerVersions(record.Request)
	if record.PolicyVersion != policy || record.SystemVersion != system {
		return false
	}
	if record.Request.ToolScope != workerToolScopeAgent {
		return record.ChildMode == "" && record.ChildSystem == "" && record.ChildFlow == nil
	}
	if !hasWorkerTools(record.ChildMode) || record.ChildSystem == "" || record.View.Depth < 1 || record.View.Depth > maxSubagentDepth {
		return false
	}
	// A pinned child is validated by its pin, like every pinned conversation;
	// the system text saved with the job is history (FLW-05).
	return record.ChildFlow == nil || validateFlowPin(*record.ChildFlow) == nil && record.ChildFlow.Profile.Mode == record.ChildMode
}

func systemWorker(meta sessionMeta) bool {
	return meta.Internal != nil && meta.Internal.Kind == "worker"
}
func canOwnWorker(meta sessionMeta) bool { return !systemWorker(meta) }

// Defaults are taken from the immutable accepted parent turn, not mutable UI
// settings. Explicit cross-provider choices do not inherit an incompatible
// model identifier or an effort that the selected adapter cannot implement.
func (s *Service) resolveSubagentRequest(scope CallScope, request WorkerRequest) (WorkerRequest, error) {
	if request.ToolScope == "" {
		request.ToolScope = workerToolScopeAgent
	}
	if request.ToolScope != workerToolScopeAgent && (request.Provider != "" || !hasAutomaticMemory(scope.Mode)) {
		return request, nil
	}
	parent, err := s.lookup(scope.SessionID)
	if err != nil {
		return request, err
	}
	parent.mu.Lock()
	defer parent.mu.Unlock()
	if !canOwnWorker(parent.meta) || !hasWorkerTools(parent.meta.Mode) {
		return request, &Error{Code: "invalid", Detail: "session cannot delegate tasks"}
	}
	for _, turn := range parent.turns {
		if turn.ID != scope.TurnID {
			continue
		}
		turn = executionTurn(turn)
		if subagents.ProviderMode(turn.Provider) != subagents.Own {
			return request, &Error{Code: "external_agent", Detail: "external agents manage their own delegation"}
		}
		if request.Provider == "" {
			request.Provider = turn.Provider
		}
		if request.Provider == turn.Provider {
			if request.Model == "" {
				request.Model = turn.Model
			}
			if request.Effort == "" && request.ToolScope == workerToolScopeAgent {
				request.Effort = turn.Effort
			}
		}
		return request, nil
	}
	return request, &Error{Code: "not_found", Detail: "parent turn not found"}
}
