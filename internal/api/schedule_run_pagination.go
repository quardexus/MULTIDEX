// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
)

// Sequence is the journal's immutable append order. An admission retry or a
// newly available receipt must not move an occurrence across page boundaries.
// Old journals are upgraded in their previous chronological order, with an
// explicit identity tie-breaker so a read-only restart assigns the same order.
func (h *scheduleRunHistory) restoreSequencesLocked() {
	for _, run := range h.runs {
		if run.Sequence > h.nextSequence {
			h.nextSequence = run.Sequence
		}
	}
	sort.Slice(h.runs, func(i, j int) bool {
		left, right := h.runs[i].timestamp(), h.runs[j].timestamp()
		if left.Equal(right) {
			return h.runs[i].key() < h.runs[j].key()
		}
		return left.Before(right)
	})
	for i := range h.runs {
		if h.runs[i].Sequence == 0 {
			h.nextSequence++
			h.runs[i].Sequence = h.nextSequence
		}
	}
}

type scheduleRunsCursor struct {
	Version int    `json:"v"`
	Scope   string `json:"scope"`
	Before  uint64 `json:"before"`
}

func scheduleRunsScope(selection scheduleSelection) string {
	// Cursor data grants no access: selectSchedule authorizes the exact current
	// task on every request before this digest is compared.
	raw, _ := json.Marshal([]string{selection.kind, selection.id, selection.session, selection.owner})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func decodeScheduleRunsCursor(raw string, selection scheduleSelection) (uint64, error) {
	if raw == "" {
		return 0, nil
	}
	if len(raw) > 256 {
		return 0, errors.New("cursor too long")
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, err
	}
	var cursor scheduleRunsCursor
	if err := json.Unmarshal(data, &cursor); err != nil {
		return 0, err
	}
	if cursor.Version != 1 || cursor.Before == 0 || cursor.Scope != scheduleRunsScope(selection) {
		return 0, errors.New("cursor does not match this history")
	}
	return cursor.Before, nil
}

func encodeScheduleRunsCursor(selection scheduleSelection, before uint64) string {
	raw, _ := json.Marshal(scheduleRunsCursor{Version: 1, Scope: scheduleRunsScope(selection), Before: before})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func pageScheduleRuns(runs []scheduleRun, selection scheduleSelection, before uint64, limit int) ([]scheduleRun, bool, string) {
	current := []scheduleRun{}
	recorded := make([]scheduleRun, 0, len(runs))
	for _, run := range runs {
		if run.Sequence == 0 {
			// Scheduler snapshots and legacy receipts are current information,
			// not manufactured journal entries. Include them only on page one,
			// in addition to its bounded page of recorded occurrences.
			if before == 0 {
				current = append(current, run)
			}
			continue
		}
		if before == 0 || run.Sequence < before {
			recorded = append(recorded, run)
		}
	}
	sort.Slice(recorded, func(i, j int) bool { return recorded[i].Sequence > recorded[j].Sequence })
	hasMore := len(recorded) > limit
	nextCursor := ""
	if hasMore {
		recorded = recorded[:limit]
		nextCursor = encodeScheduleRunsCursor(selection, recorded[len(recorded)-1].Sequence)
	}
	return append(current, recorded...), hasMore, nextCursor
}
