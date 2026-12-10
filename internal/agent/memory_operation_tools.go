// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"strings"
)

func (s *Service) callMemoryTool(ctx context.Context, scope CallScope, name string, raw json.RawMessage) (json.RawMessage, error) {
	if strings.HasPrefix(name, "memory.history.") {
		return s.callWorkingHistoryTool(scope, name, raw)
	}
	if name == "memory.lessons" {
		return s.callLessonsTool(scope, raw)
	}
	if name != "memory.record" && name != "memory.recall" && name != "memory.get" {
		return s.callMemoryObservation(ctx, scope, name, raw)
	}
	var value MemoryOperationView
	var err error
	if name == "memory.get" {
		var args struct {
			OperationID string `json:"operation_id"`
		}
		if err = json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		value, err = s.GetMemoryOperation(scope.SessionID, args.OperationID)
	} else {
		var request MemoryOperationRequest
		if err = json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		request.Trigger = "explicit"
		request.Kind = "record"
		if name == "memory.recall" {
			request.Kind = "recall"
		}
		value, err = s.StartMemoryOperation(ctx, scope, request)
		if err == nil && !memoryOperationTerminal(value.State) {
			value, err = s.WaitMemoryOperation(ctx, scope.SessionID, value.ID)
		}
	}
	if err != nil {
		return nil, err
	}
	// Full jobs, live counters and working cache belong in the owned status UI.
	// Keep the action receipt focused on the actual effect and recall evidence.
	result := map[string]interface{}{
		"operation_id": value.ID, "request_id": value.RequestID, "session_id": value.SessionID,
		"parent_turn_id": value.ParentTurnID, "kind": value.Kind, "state": value.State,
		"provider": value.Provider, "model": value.Model, "durable": value.Durable,
	}
	if value.Commit != nil {
		result["commit"] = value.Commit
		if value.Kind == "record" && value.State == "completed" {
			if record, readErr := s.memoryOperationRecord(value.ID); readErr == nil && record.Prepared != nil {
				result["notes_written"] = len(record.Prepared.Commit.Notes)
				if len(record.Prepared.UnchangedNotes) > 0 {
					result["unchanged_notes"] = record.Prepared.UnchangedNotes
				}
			}
		}
	}
	if value.Recall != nil {
		result["recall"] = value.Recall
	}
	if value.Error != "" {
		result["error"] = value.Error
	}
	return json.Marshal(result)
}
