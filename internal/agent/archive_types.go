// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

const archiveSchema = "mdx-agent-call/1"
const archiveChunkBytes = 8 << 10
const archiveRecordBytes = 64 << 10
const archiveReplyBytes = 6 << 10

// ArchivePrefix pins an immutable readable prefix. Synced describes successful
// file Sync calls in this process; recovered only describes complete records
// observed on disk. Neither is evidence of provider acceptance.
type ArchivePrefix struct {
	SessionID   string           `json:"session_id"`
	CallID      string           `json:"call_id"`
	Seq         uint64           `json:"seq"`
	Bytes       int64            `json:"bytes"`
	Fields      map[string]int64 `json:"fields"`
	Sealed      bool             `json:"sealed"`
	Source      string           `json:"source"`
	UnknownTail bool             `json:"unknown_tail,omitempty"`
}

type ArchiveWindow struct {
	Field       string `json:"field"`
	Seq         uint64 `json:"seq"`
	Bytes       int64  `json:"bytes"`
	Text        string `json:"text"`
	Offset      int64  `json:"offset"`
	NextOffset  int64  `json:"next_offset"`
	Total       int64  `json:"total"`
	Sealed      bool   `json:"sealed"`
	Source      string `json:"source"`
	UnknownTail bool   `json:"unknown_tail,omitempty"`
}

type ArchiveMatch struct {
	Offset  int64  `json:"offset"`
	End     int64  `json:"end"`
	Excerpt string `json:"excerpt"`
}

type ArchiveSearch struct {
	Matches      []ArchiveMatch `json:"matches"`
	NextCursor   string         `json:"next_cursor,omitempty"`
	Complete     bool           `json:"complete"`
	ScannedBytes int64          `json:"scanned_bytes"`
	Seq          uint64         `json:"seq"`
	Bytes        int64          `json:"bytes"`
}

type archiveRecord struct {
	Seq       uint64 `json:"seq"`
	Kind      string `json:"kind"`
	Field     string `json:"field,omitempty"`
	Offset    int64  `json:"offset,omitempty"`
	Text      string `json:"text,omitempty"`
	Schema    string `json:"schema,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	CallID    string `json:"call_id,omitempty"`
}
