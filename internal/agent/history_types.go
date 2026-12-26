// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

// HistorySource identifies one immutable piece of durable conversation
// history. Ref is opaque and pins the saved turn plus any call-archive prefix.
type HistorySource struct {
	Ref          string `json:"ref"`
	Kind         string `json:"kind"`
	TurnID       string `json:"turn_id"`
	TurnNumber   uint64 `json:"turn_number"`
	TurnRevision uint64 `json:"turn_revision"`
	StepID       string `json:"step_id,omitempty"`
	CallID       string `json:"call_id,omitempty"`
	Field        string `json:"field,omitempty"`
	Sealed       bool   `json:"sealed"`
	Completeness string `json:"completeness"`
}

type HistoryWindow struct {
	Scope      HistoryScope  `json:"scope"`
	Source     HistorySource `json:"source"`
	Text       string        `json:"text"`
	Offset     int64         `json:"offset"`
	NextOffset int64         `json:"next_offset"`
	Total      int64         `json:"total"`
}

type HistoryMatch struct {
	Source  HistorySource `json:"source"`
	Offset  int64         `json:"offset"`
	End     int64         `json:"end"`
	Excerpt string        `json:"excerpt"`
}

type HistorySearch struct {
	Scope        HistoryScope   `json:"scope"`
	Matches      []HistoryMatch `json:"matches"`
	NextCursor   string         `json:"next_cursor,omitempty"`
	Complete     bool           `json:"complete"`
	ScannedBytes int64          `json:"scanned_bytes"`
	// Unreadable names calls whose archives could not be read and were passed over.
	Unreadable []string `json:"unreadable_calls,omitempty"`
}
