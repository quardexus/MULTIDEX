// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"strings"
	"unicode/utf8"
)

// Automatic recording cannot treat the assistant's final answer as an
// independent durable fact. Keep this source in cursor order (including old
// persisted cursor identities), but consume it without inference or note/cache
// changes. Explicit recording, recall and user/tool history retain their own
// evidence contracts; this policy does not classify text by its contents.
func memoryAutomaticTurnOutput(record memoryOperationRecord) bool {
	return record.View.Kind == "record" && hasHostAutomaticMemory(record.View.Mode) && record.Request.Trigger == "completed_turn" &&
		record.Source != nil && record.Source.Source.Kind == "turn_output"
}

func prepareMemoryOutputCursor(record memoryOperationRecord) (memoryPreparedOperation, error) {
	if !memoryAutomaticTurnOutput(record) {
		return memoryPreparedOperation{}, &Error{Code: "invalid", Detail: "memory output cursor requires automatic assistant history"}
	}
	source, base := record.Source, record.View.Base
	if base.Dialog == nil || source.Source.Ref == "" || !source.Source.Sealed || source.Source.Completeness != "exact" ||
		source.Offset < 0 || source.NextOffset <= source.Offset || source.NextOffset > source.Total ||
		!utf8.ValidString(source.Text) || int64(utf8.RuneCountInString(source.Text)) != source.NextOffset-source.Offset {
		return memoryPreparedOperation{}, &Error{Code: "invalid", Detail: "memory output cursor requires a bounded exact sealed source"}
	}
	// Total belongs to the pinned immutable history source. Excluding the whole
	// source by role does not assert that the bounded window read its unseen
	// suffix. Skip that suffix too, so long answers cannot exhaust the pump and
	// reappear as candidate facts on a later turn.
	commit := MemoryCommitRequest{RequestID: "memory-commit-" + strings.TrimPrefix(record.View.ID, "memory-"), InputSHA256: record.RequestSHA256,
		ExpectedGlobalRevision: base.GlobalRevision, DialogID: record.View.SessionID, ExpectedDialogRevision: base.Dialog.Revision,
		Cursor: &MemoryCursorUpdate{ExpectedRevision: base.Dialog.Cursor.Revision, SourceRef: memoryHistoryIdentity(source.Source), Offset: source.Total}}
	normalized, mutation, err := normalizeMemoryCommit(commit)
	if err != nil {
		return memoryPreparedOperation{}, err
	}
	return memoryPreparedOperation{Commit: normalized, MutationSHA256: mutation}, nil
}
