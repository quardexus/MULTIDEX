// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "unicode/utf8"

const (
	memorySelectionSchema     = "mdx-memory-selection/1"
	memoryRecordSchema        = "mdx-memory-record/1"
	memoryRecallSchema        = "mdx-memory-recall/1"
	maxMemorySelectedReads    = 8
	maxMemoryRecallBytes      = 16 << 10
	maxActiveMemoryOperations = 8
)

type memorySelectedRead struct {
	Ref    string `json:"ref"`
	Offset int64  `json:"offset"`
	Limit  int    `json:"limit"`
}

type memorySelectionProposal struct {
	Schema string               `json:"schema"`
	State  string               `json:"state"`
	Reads  []memorySelectedRead `json:"reads"`
	Reason string               `json:"reason,omitempty"`
}

type memoryRecordPatchProposal struct {
	Ref    string `json:"ref"`
	Offset int64  `json:"offset"`
	Before string `json:"before"`
	After  string `json:"after"`
}

type memoryRecordNoteProposal struct {
	Path             string                     `json:"path"`
	ExpectedRevision uint64                     `json:"expected_revision"`
	Content          string                     `json:"content,omitempty"`
	Patch            *memoryRecordPatchProposal `json:"patch,omitempty"`
}

type memoryRecordProposal struct {
	Schema    string                     `json:"schema"`
	State     string                     `json:"state"`
	Reason    string                     `json:"reason,omitempty"`
	NextCache *string                    `json:"next_cache"`
	Notes     []memoryRecordNoteProposal `json:"notes"`
	Conflicts []memoryConflictProposal   `json:"conflicts,omitempty"`
}

type memoryRecallItemProposal struct {
	Ref    string `json:"ref"`
	Offset int64  `json:"offset"`
	Text   string `json:"text"`
}

type memoryRecallProposal struct {
	Schema    string                     `json:"schema"`
	State     string                     `json:"state"`
	Reason    string                     `json:"reason,omitempty"`
	NextCache *string                    `json:"next_cache"`
	Items     []memoryRecallItemProposal `json:"items"`
}

type memoryPreparedOperation struct {
	// DeferralReason is returned to the operation, never committed as memory.
	DeferralReason string              `json:"-"`
	Commit         MemoryCommitRequest `json:"commit"`
	MutationSHA256 string              `json:"mutation_sha256"`
	Recall         *MemoryRecallResult `json:"recall,omitempty"`
	UnchangedNotes []MemoryReadWindow  `json:"unchanged_notes,omitempty"`
}

type memorySelectedWindow struct {
	Handle string
	Window MemoryReadWindow
}

type memorySelectionBinding struct {
	Handle string           `json:"handle"`
	Source MemoryNoteSource `json:"source"`
}

func cloneMemoryRecall(value *MemoryRecallResult) *MemoryRecallResult {
	if value == nil {
		return nil
	}
	out := *value
	out.Sources = append([]MemoryRecallSource(nil), value.Sources...)
	return &out
}

func validateMemoryPreparedOperation(prepared memoryPreparedOperation, view MemoryOperationView) error {
	if prepared.DeferralReason != "" {
		return memoryError("storage", "a deferred memory proposal cannot be committed")
	}
	normalized, mutation, err := normalizeMemoryCommit(prepared.Commit)
	if err != nil || mutation != prepared.MutationSHA256 || normalized.DialogID != view.SessionID || normalized.RequestID == "" {
		return memoryError("storage", "prepared memory operation differs")
	}
	if len(prepared.UnchangedNotes) > maxMemorySelectedReads || len(prepared.UnchangedNotes) > 0 && (view.Kind != "record" || len(prepared.Commit.Notes) != 0) {
		return memoryError("storage", "verified unchanged notes differ")
	}
	total := 0
	for _, window := range prepared.UnchangedNotes {
		total += len(window.Text)
		if window.Source.Ref == "" || window.Source.Ref != window.Evidence.Ref || window.Offset < 0 || window.NextOffset > window.Total ||
			window.NextOffset-window.Offset != int64(utf8.RuneCountInString(window.Text)) || window.Evidence.TextSHA256 != memoryHash([]byte(window.Text)) || total > maxWorkerMaterialBytes {
			return memoryError("storage", "verified unchanged note evidence differs")
		}
	}
	if prepared.Recall != nil {
		if view.Kind != "recall" || !utf8.ValidString(prepared.Recall.Text) || len(prepared.Recall.Text) > maxMemoryRecallBytes || len(prepared.Recall.Sources) > maxMemorySelectedReads {
			return memoryError("storage", "prepared memory recall differs")
		}
		for _, source := range prepared.Recall.Sources {
			if source.Source.Ref == "" || source.Offset < 0 || source.NextOffset < source.Offset || source.Total < source.NextOffset || !memorySHA256.MatchString(source.TextSHA256) {
				return memoryError("storage", "prepared memory recall source differs")
			}
		}
	}
	return nil
}
