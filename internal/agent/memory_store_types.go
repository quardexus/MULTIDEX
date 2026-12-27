// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "time"

const (
	memoryStoreSchema       = "mdx-agent-memory-state/2"
	memoryStoreLegacySchema = "mdx-agent-memory-state/1"
	// A sparse generation holds only the notes its own commit changed. Every
	// other note stays in the generation of the receipt that recorded its
	// revision; retention keeps every receipt and directory that changed
	// notes. Older binaries refuse this schema, as they refused any store
	// larger than memorySelfContainedNotes or memorySelfContainedBytes.
	memoryStoreSparseSchema = "mdx-agent-memory-state/3"
	memoryManifestSchema    = "mdx-agent-memory-manifest/1"
	memoryActiveSchema      = "mdx-agent-memory-active/1"
	memoryRefVersion        = 1
	maxMemoryDepth          = 8
	maxMemoryPathBytes      = 512
	maxMemorySegmentBytes   = 128
	maxMemoryNoteBytes      = 64 << 10
	maxMemoryCacheBytes     = 16 << 10
	// Smart Memory has no total for notes or bytes, and no create is refused
	// for a crowded folder. The entries of a folder are the distinct names,
	// compared without case, of the notes and subfolders directly in it. A
	// folder with more than this many is regrouped in the background: similar
	// entries move into new subfolders one level deeper.
	memoryFolderRegroupThreshold = 64
	// A regroup leaves a folder at most this many direct entries, so the next
	// few creates do not trigger it again.
	memoryFolderRegroupTarget = 48
	// One regroup creates at most this many subfolders: one entry each of
	// the structured result (mdx-memory-record/1 carries at most eight).
	maxMemoryRegroupGroups = 8
	// Moves are host-owned: only this reserved dialog commits them, with the
	// regroup log as its cache, and its receipts record moved notes, which
	// stay stored where their content was written.
	memoryRegroupDialog = "chat-00000000000000000000000000000000"
	// Provenance of a moved note: each earlier path, and the path whose
	// generation holds its bytes.
	memoryMovedFromKind = "memory_moved_from"
	memoryStoredAtKind  = "memory_stored_at"
	// While a store is no larger than what older binaries held, each commit
	// that changes notes writes a self-contained generation in their format,
	// so they keep reading it. Beyond that it writes a sparse generation.
	memorySelfContainedNotes = 256
	memorySelfContainedBytes = 4 << 20
	// Request receipts and dialogs have no total. A receipt is kept by the
	// rules in retainMemoryRequests, among them its dialog's newest few.
	memoryReceiptsPerDialog = 4
	maxMemoryMutations      = 16
	maxMemoryProvenance     = 32
	maxMemoryProvenanceRef  = 4096
	maxMemoryReadRunes      = 4096
	maxMemoryReplyBytes     = 6 << 10
	maxMemorySearchBytes    = 1 << 20
	maxMemorySearchMatches  = 20
	// One Search page reads at most this many notes and names at most this many
	// that cannot be read; its cursor continues.
	maxMemorySearchNotes      = 256
	maxMemorySearchUnreadable = 4
)

type MemoryProvenance struct {
	Kind   string `json:"kind"`
	Ref    string `json:"ref"`
	SHA256 string `json:"sha256,omitempty"`
}

type MemoryCacheState struct {
	Revision uint64 `json:"revision"`
	Text     string `json:"text"`
}

type MemoryCursorState struct {
	Revision  uint64 `json:"revision"`
	SourceRef string `json:"source_ref,omitempty"`
	Offset    int64  `json:"offset"`
}

type MemoryRouteState struct {
	Revision uint64 `json:"revision"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Source   string `json:"source,omitempty"`
	TurnID   string `json:"turn_id,omitempty"`
}

type MemoryDialogState struct {
	ID        string            `json:"id"`
	Revision  uint64            `json:"revision"`
	Cache     MemoryCacheState  `json:"cache"`
	Cursor    MemoryCursorState `json:"cursor"`
	Route     MemoryRouteState  `json:"route"`
	UpdatedAt time.Time         `json:"updated_at"`
}

type MemorySnapshot struct {
	Generation     string             `json:"generation,omitempty"`
	ManifestSHA256 string             `json:"manifest_sha256,omitempty"`
	GlobalRevision uint64             `json:"global_revision"`
	NoteCount      int                `json:"note_count"`
	Dialog         *MemoryDialogState `json:"dialog,omitempty"`
}

type MemoryCacheUpdate struct {
	ExpectedRevision uint64 `json:"expected_revision"`
	Text             string `json:"text"`
}

type MemoryCursorUpdate struct {
	ExpectedRevision uint64 `json:"expected_revision"`
	SourceRef        string `json:"source_ref,omitempty"`
	Offset           int64  `json:"offset"`
}

type MemoryRouteUpdate struct {
	ExpectedRevision uint64 `json:"expected_revision"`
	Provider         string `json:"provider"`
	Model            string `json:"model,omitempty"`
	Source           string `json:"source,omitempty"`
	TurnID           string `json:"turn_id,omitempty"`
}

// MemoryReadEvidence is emitted by Read. A patch must carry the exact evidence
// window that contains its old text; the store verifies the immutable note ref
// and window hash before preserving all bytes outside the requested range.
type MemoryReadEvidence struct {
	Ref        string `json:"ref"`
	Offset     int64  `json:"offset"`
	NextOffset int64  `json:"next_offset"`
	TextSHA256 string `json:"text_sha256"`
}

type MemoryNotePatch struct {
	Offset   int64              `json:"offset"`
	Before   string             `json:"before"`
	After    string             `json:"after"`
	Evidence MemoryReadEvidence `json:"evidence"`
}

type MemoryNoteMutation struct {
	Path             string             `json:"path"`
	ExpectedRevision uint64             `json:"expected_revision"`
	Content          string             `json:"content,omitempty"` // create only
	Patch            *MemoryNotePatch   `json:"patch,omitempty"`   // update only
	Provenance       []MemoryProvenance `json:"provenance"`
}

type MemoryCommitRequest struct {
	RequestID              string               `json:"request_id"`
	InputSHA256            string               `json:"input_sha256"`
	ExpectedGlobalRevision uint64               `json:"expected_global_revision"`
	DialogID               string               `json:"dialog_id"`
	ExpectedDialogRevision uint64               `json:"expected_dialog_revision"`
	Cache                  *MemoryCacheUpdate   `json:"cache,omitempty"`
	Cursor                 *MemoryCursorUpdate  `json:"cursor,omitempty"`
	Route                  *MemoryRouteUpdate   `json:"route,omitempty"`
	Notes                  []MemoryNoteMutation `json:"notes,omitempty"`
	// Moves rename folder entries; only memoryRegroupDialog commits them.
	Moves []MemoryEntryMove `json:"moves,omitempty"`
}

// MemoryEntryMove renames one entry of a folder: a note, or a folder with
// every note below it. A moved note keeps its revision and content, and its
// provenance records where it was (memoryMovedFromKind) and where its bytes
// stay (memoryStoredAtKind).
type MemoryEntryMove struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type MemoryNoteRevision struct {
	Path     string `json:"path"`
	Revision uint64 `json:"revision"`
	SHA256   string `json:"sha256"`
}

type MemoryCommitReceipt struct {
	RequestID      string               `json:"request_id"`
	InputSHA256    string               `json:"input_sha256"`
	MutationSHA256 string               `json:"mutation_sha256"`
	Generation     string               `json:"generation"`
	ManifestSHA256 string               `json:"manifest_sha256"`
	GlobalRevision uint64               `json:"global_revision"`
	DialogRevision uint64               `json:"dialog_revision"`
	Notes          []MemoryNoteRevision `json:"notes,omitempty"`
	Durable        bool                 `json:"durable"`
	Replayed       bool                 `json:"replayed,omitempty"`
}

type MemoryNoteSource struct {
	Ref              string `json:"ref"`
	Path             string `json:"path"`
	Revision         uint64 `json:"revision"`
	SHA256           string `json:"sha256"`
	Bytes            int64  `json:"bytes"`
	Runes            int64  `json:"runes"`
	ProvenanceCount  int    `json:"provenance_count"`
	ProvenanceSHA256 string `json:"provenance_sha256"`
}

type MemoryProvenancePage struct {
	Source     MemoryNoteSource         `json:"source"`
	Entries    []MemoryProvenanceWindow `json:"entries"`
	NextCursor string                   `json:"next_cursor,omitempty"`
	Complete   bool                     `json:"complete"`
}

type MemoryProvenanceWindow struct {
	Index      int    `json:"index"`
	Kind       string `json:"kind"`
	SHA256     string `json:"sha256,omitempty"`
	Ref        string `json:"ref"`
	Offset     int64  `json:"offset"`
	NextOffset int64  `json:"next_offset"`
	Total      int64  `json:"total"`
	RefSHA256  string `json:"ref_sha256"`
}

type MemoryTreeEntry struct {
	Path   string            `json:"path"`
	Kind   string            `json:"kind"` // directory | note
	Source *MemoryNoteSource `json:"source,omitempty"`
	// MovedFrom lists the earlier paths of a regrouped note, newest first.
	MovedFrom []string `json:"moved_from,omitempty"`
}

type MemoryTreePage struct {
	Generation     string            `json:"generation,omitempty"`
	GlobalRevision uint64            `json:"global_revision"`
	Prefix         string            `json:"prefix,omitempty"`
	Depth          int               `json:"depth"`
	Entries        []MemoryTreeEntry `json:"entries"`
	NextCursor     string            `json:"next_cursor,omitempty"`
	Complete       bool              `json:"complete"`
}

type MemoryReadWindow struct {
	Source     MemoryNoteSource   `json:"source"`
	Text       string             `json:"text"`
	Offset     int64              `json:"offset"`
	NextOffset int64              `json:"next_offset"`
	Total      int64              `json:"total"`
	Evidence   MemoryReadEvidence `json:"evidence"`
}

type MemorySearchMatch struct {
	Source  MemoryNoteSource `json:"source"`
	Offset  int64            `json:"offset"`
	End     int64            `json:"end"`
	Excerpt string           `json:"excerpt"`
}

type MemorySearchPage struct {
	Generation     string              `json:"generation,omitempty"`
	GlobalRevision uint64              `json:"global_revision"`
	Query          string              `json:"query"`
	Matches        []MemorySearchMatch `json:"matches"`
	NextCursor     string              `json:"next_cursor,omitempty"`
	Complete       bool                `json:"complete"`
	ScannedBytes   int64               `json:"scanned_bytes"`
	// Unreadable names notes the search had to leave out: their files are missing
	// or were changed outside Multidex.
	Unreadable []string `json:"unreadable_notes,omitempty"`
}
