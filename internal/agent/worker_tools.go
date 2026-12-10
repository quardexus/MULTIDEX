// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"fmt"
)

func isWorkerTool(name string) bool {
	return name == "workers.start" || name == "workers.get" || name == "workers.wait" || name == "workers.list" || name == "workers.read"
}

// A model supplies either its own text or an owned opaque ref. Provenance is
// constructed from the exact saved window, never accepted from tool arguments.
func (s *Service) prepareWorkerTool(scope CallScope, raw json.RawMessage) (WorkerRequest, error) {
	var args struct {
		RequestID       string   `json:"request_id"`
		Objective       string   `json:"objective"`
		Constraints     []string `json:"constraints"`
		SuccessCriteria []string `json:"success_criteria"`
		Materials       []struct {
			Text   *string `json:"text"`
			Ref    *string `json:"ref"`
			Offset int64   `json:"offset"`
			Limit  int     `json:"limit"`
		} `json:"materials"`
		Provider  string `json:"provider"`
		Model     string `json:"model"`
		Effort    string `json:"effort"`
		ToolScope string `json:"tool_scope"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return WorkerRequest{}, err
	}
	request := WorkerRequest{RequestID: args.RequestID, Objective: args.Objective, Constraints: args.Constraints,
		SuccessCriteria: args.SuccessCriteria, Provider: args.Provider, Model: args.Model, Effort: args.Effort, ToolScope: args.ToolScope}
	for _, item := range args.Materials {
		if (item.Text == nil) == (item.Ref == nil) {
			return WorkerRequest{}, fmt.Errorf("each material requires exactly one of text or ref")
		}
		if item.Text != nil {
			if item.Offset != 0 {
				return WorkerRequest{}, fmt.Errorf("explicit text does not accept a nonzero history offset")
			}
			request.Material = append(request.Material, WorkerMaterial{Text: *item.Text})
			continue
		}
		history, err := s.HistoryScopeForTurn(scope.SessionID, scope.TurnID)
		if err != nil {
			return WorkerRequest{}, err
		}
		window, err := s.readVisibleHistory(scope.SessionID, history, *item.Ref, item.Offset, item.Limit)
		if err != nil {
			return WorkerRequest{}, err
		}
		request.Material = append(request.Material, WorkerMaterial{Text: window.Text,
			Provenance: &WorkerMaterialProvenance{Scope: window.Scope, Source: window.Source,
				Offset: window.Offset, NextOffset: window.NextOffset, Total: window.Total}})
	}
	request, err := s.resolveSubagentRequest(scope, request)
	if err != nil {
		return WorkerRequest{}, err
	}
	return validateWorkerRequest(request)
}

func (s *Service) callWorkerTool(ctx context.Context, scope CallScope, name string, raw json.RawMessage, prepared *WorkerRequest) (json.RawMessage, error) {
	var args struct {
		JobID  string `json:"job_id"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
		Field  string `json:"field"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	var result interface{}
	var err error
	switch name {
	case "workers.start":
		if prepared == nil {
			return nil, fmt.Errorf("worker input was not prepared")
		}
		result, err = s.StartJob(ctx, scope, *prepared)
	case "workers.get":
		result, err = s.GetJob(scope.SessionID, args.JobID)
	case "workers.wait":
		result, err = s.WaitJob(ctx, scope.SessionID, args.JobID)
	case "workers.list":
		var jobs []WorkerView
		jobs, err = s.ListJobs(scope.SessionID, args.Limit)
		result = map[string]interface{}{"jobs": jobs}
	case "workers.read":
		job, readErr := s.GetJob(scope.SessionID, args.JobID)
		if readErr != nil {
			return nil, readErr
		}
		if !job.Durable || !job.Result.Durable || job.Child.TurnID == "" {
			return nil, fmt.Errorf("worker has no durable terminal result to read")
		}
		var window TextWindow
		window, err = s.ReadText(job.Child.SessionID, job.Child.TurnID, args.Field, args.Offset, args.Limit)
		result = map[string]interface{}{"job_id": job.ID, "child": job.Child, "field": args.Field, "window": window}
	default:
		return nil, fmt.Errorf("unsupported worker operation")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}
