// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"fmt"
)

func isMemoryTool(name string) bool {
	switch name {
	case "memory.status", "memory.tree", "memory.read", "memory.search", "memory.provenance", "memory.record", "memory.recall", "memory.get",
		"memory.history.search", "memory.history.read", "memory.history.edit", "memory.history.delete", "memory.lessons":
		return true
	default:
		return false
	}
}

// The caller has already persisted the local read intent. Hold the enable
// fence through the complete bounded read so OFF cannot race a later scan.
func (s *Service) callMemoryObservation(ctx context.Context, scope CallScope, name string, raw json.RawMessage) (json.RawMessage, error) {
	if !hasMemoryTools(scope.Mode) {
		return nil, &Error{Code: "invalid", Detail: "memory tools require tools/7"}
	}
	if name == "memory.status" {
		value, err := s.MemoryStatus(ctx, scope.SessionID)
		if err != nil {
			return nil, err
		}
		// A status receipt must not duplicate sixteen job results and working
		// caches into the parent's context. Exact operation evidence is lazy.
		operations := make([]map[string]interface{}, 0, len(value.Operations))
		for _, operation := range value.Operations {
			item := map[string]interface{}{"operation_id": operation.ID, "request_id": operation.RequestID,
				"parent_turn_id": operation.ParentTurnID, "kind": operation.Kind, "state": operation.State,
				"provider": operation.Provider, "model": operation.Model, "durable": operation.Durable}
			if operation.Commit != nil {
				item["commit"] = map[string]interface{}{"generation": operation.Commit.Generation, "manifest_sha256": operation.Commit.ManifestSHA256,
					"global_revision": operation.Commit.GlobalRevision, "dialog_revision": operation.Commit.DialogRevision, "note_count": len(operation.Commit.Notes)}
			}
			operations = append(operations, item)
		}
		result := map[string]interface{}{"enabled": value.Enabled, "session_id": value.SessionID, "epoch": value.Epoch, "operations": operations}
		if value.Store != nil {
			result["store"] = map[string]interface{}{"generation": value.Store.Generation, "global_revision": value.Store.GlobalRevision, "note_count": value.Store.NoteCount}
		}
		if regroup := value.Regroup; regroup != nil {
			// Where regrouped notes went: a bounded summary of the latest.
			summary := map[string]interface{}{"state": regroup.State, "folder": regroup.Folder, "detail": regroup.Detail, "crowded": regroup.Crowded}
			recent := regroup.Recent
			if len(recent) > 3 {
				recent = recent[:3]
			}
			items := make([]map[string]interface{}, 0, len(recent))
			for _, record := range recent {
				groups := make([]map[string]interface{}, 0, len(record.Groups))
				for _, group := range record.Groups {
					groups = append(groups, map[string]interface{}{"folder": group.Folder, "count": group.Count})
				}
				items = append(items, map[string]interface{}{"at": record.At, "folder": record.Folder, "before": record.Before, "after": record.After,
					"moved": record.Moved, "notes": record.Notes, "by": record.By, "groups": groups})
			}
			summary["recent"] = items
			result["regroup"] = summary
		}
		return json.Marshal(result)
	}
	if err := s.validateMemoryOwner(scope.SessionID, false); err != nil {
		return nil, err
	}
	var args struct {
		Prefix string `json:"prefix"`
		Cursor string `json:"cursor"`
		Ref    string `json:"ref"`
		Query  string `json:"query"`
		Offset int64  `json:"offset"`
		Depth  int    `json:"depth"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return nil, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	enabled, err := s.memory.reconcilePreferenceLocked()
	if err != nil {
		return nil, &Error{Code: "storage", Detail: err.Error()}
	}
	if !enabled {
		return nil, &Error{Code: "disabled", Detail: "Smart Memory is disabled; only the user's settings can enable it"}
	}
	store, err := s.memory.storeForSessionLocked(scope.SessionID)
	if err != nil {
		return nil, err
	}
	var value interface{}
	switch name {
	case "memory.tree":
		value, err = store.Tree(args.Prefix, args.Cursor, args.Depth, args.Limit)
	case "memory.read":
		var window MemoryReadWindow
		var movedFrom []string
		window, movedFrom, err = store.ReadNote(args.Ref, args.Offset, args.Limit)
		value = struct {
			MemoryReadWindow
			MovedFrom []string `json:"moved_from,omitempty"` // earlier paths of a regrouped note
		}{window, movedFrom}
	case "memory.search":
		value, err = store.Search(args.Query, args.Cursor, args.Limit)
	case "memory.provenance":
		value, err = store.Provenance(args.Ref, args.Cursor, args.Limit)
	default:
		return nil, fmt.Errorf("unknown memory observation %q", name)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}
