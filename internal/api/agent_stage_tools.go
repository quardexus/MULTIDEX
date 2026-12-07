// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
)

// This early check preserves the authored-icon admission rule when a new
// package is assembled over several calls. The final build validates the
// resulting icon bytes, including replacements and inherited whitespace.
func agentDraftIconPresent(base appbuild.Artifact, changes []appbuild.Change) bool {
	present := false
	for _, file := range base.Files {
		if file.Path == "icon.svg" && file.Bytes > 0 {
			present = true
		}
	}
	for _, change := range changes {
		if change.Path != "icon.svg" {
			continue
		}
		switch change.Op {
		case "write":
			present = change.Content != nil && strings.TrimSpace(*change.Content) != ""
		case "delete":
			present = false
		}
	}
	return present
}

// Draft receipts contain an index delta, never file bodies. The complete,
// immutable index remains available through the ordinary source readers.
func agentDraftReceipt(id string, draft, base appbuild.Artifact) agent.ToolReceipt {
	previous := make(map[string]appbuild.File, len(base.Files))
	for _, file := range base.Files {
		previous[file.Path] = file
	}
	changed := make([]appbuild.File, 0)
	for _, file := range draft.Files {
		old, exists := previous[file.Path]
		if !exists || old != file {
			changed = append(changed, file)
		}
		delete(previous, file.Path)
	}
	deleted := make([]string, 0, len(previous))
	// Retain the base index order for deterministic receipts.
	for _, file := range base.Files {
		if _, exists := previous[file.Path]; exists {
			deleted = append(deleted, file.Path)
		}
	}
	result := map[string]interface{}{
		"app": draft.Binding.App, "draft_ref": draft.Ref, "staged": true, "built": false,
		"version": draft.Manifest.Version, "type": draft.Manifest.Type,
		"changed_files_total": len(changed), "deleted_files_total": len(deleted),
		"files_hint": "Use sources.list with ref=draft_ref for the full immutable file index; sources.read and sources.search read this draft.",
	}
	if draft.ForkedFrom != nil {
		result["forked_from"] = draft.ForkedFrom
	}
	files := changed[:min(20, len(changed))]
	removed := deleted[:min(20, len(deleted))]
	for {
		result["files"], result["deleted_files"] = files, removed
		result["files_truncated"] = len(files) < len(changed) || len(removed) < len(deleted)
		receipt := agentBuildReceipt(id, result)
		if receipt.OK && len(receipt.Result) <= 6<<10 {
			return receipt
		}
		if len(files) > 0 {
			files = files[:len(files)-1]
		} else if len(removed) > 0 {
			removed = removed[:len(removed)-1]
		} else {
			failure := agentToolFailure("stage_result_too_large", "draft metadata exceeds the bounded result size")
			failure.CallID, failure.MayHaveExecuted = id, true
			return failure
		}
	}
}

func agentBuildChangeFailure(id string, input agentBuildInput, capability string, err error) agent.ToolReceipt {
	receipt := agentToolFailure("invalid_changes", err.Error())
	receipt.CallID = id
	receipt.Error.SchemaPath = "$.changes"
	receipt.Error.Hint = strings.ReplaceAll(agentInvalidChangesHint, "apps.build", capability)
	if capability == "apps.stage" {
		receipt.Error.Hint = strings.Replace(receipt.Error.Hint, "No candidate", "No draft", 1)
	}
	detail := &appbuild.ChangeDiagnostic{Code: "invalid_changes"}
	var rejection *appbuild.ChangeError
	if errors.As(err, &rejection) && rejection.Detail != nil {
		detail = rejection.Detail
		for i, change := range input.Changes {
			if change.Path == detail.Path {
				receipt.Error.SchemaPath = fmt.Sprintf("$.changes[%d]", i)
				if detail.EditIndex != nil {
					receipt.Error.SchemaPath += fmt.Sprintf(".edits[%d]", *detail.EditIndex)
				}
				break
			}
		}
		if detail.ActualSHA256 != "" || detail.ExpectedSHA256 != "" {
			receipt.Error.SchemaPath += ".expected_sha256"
			receipt.Error.Hint = "No changes were applied. Read the exact file from base_ref with sources.read, use its observed sha256 as expected_sha256, then retry " + capability + "."
		} else if detail.MatchCount != nil {
			receipt.Error.SchemaPath += ".search"
			receipt.Error.Message = fmt.Sprintf("%s in %q: match_count=%d", detail.Code, detail.Path, *detail.MatchCount)
			if detail.EditIndex != nil {
				receipt.Error.Message += fmt.Sprintf(", edit_index=%d", *detail.EditIndex)
			}
			receipt.Error.Hint = "No changes were applied. Each replacement search must match exactly once in the original file, and edits must not overlap. Read the relevant source window, correct the searches and retry " + capability + "."
		}
	}
	// This classification is emitted only for the workspace's preflight
	// rejection, never for an I/O/integrity failure or an uncertain mutation.
	receipt.Result, _ = json.Marshal(map[string]interface{}{
		"change_error": detail, "applied": false, "base_ref": input.BaseRef,
	})
	return receipt
}
