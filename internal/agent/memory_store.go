// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/securematerial"
)

var (
	memoryGenerationName = regexp.MustCompile(`^generation-[a-f0-9]{32}$`)
	memorySHA256         = regexp.MustCompile(`^[a-f0-9]{64}$`)
	memoryStoreLocks     sync.Map
)

type memoryNoteMeta struct {
	Path       string             `json:"path"`
	Revision   uint64             `json:"revision"`
	SHA256     string             `json:"sha256"`
	Bytes      int64              `json:"bytes"`
	Runes      int64              `json:"runes"`
	Provenance []MemoryProvenance `json:"provenance"`
}

type memoryRequestRecord struct {
	InputSHA256    string               `json:"input_sha256"`
	MutationSHA256 string               `json:"mutation_sha256"`
	Generation     string               `json:"generation"`
	ManifestSHA256 string               `json:"manifest_sha256,omitempty"`
	GlobalRevision uint64               `json:"global_revision"`
	DialogRevision uint64               `json:"dialog_revision"`
	Notes          []MemoryNoteRevision `json:"notes,omitempty"`
}

type memoryState struct {
	Schema               string `json:"schema"`
	Generation           string `json:"generation"`
	ParentGeneration     string `json:"parent_generation,omitempty"`
	ParentManifestSHA256 string `json:"parent_manifest_sha256,omitempty"`
	// Service-only commits retain one direct, immutable note snapshot. The
	// source is always a self-contained generation, never a chain of overlays.
	NotesGeneration     string                         `json:"notes_generation,omitempty"`
	NotesManifestSHA256 string                         `json:"notes_manifest_sha256,omitempty"`
	GlobalRevision      uint64                         `json:"global_revision"`
	Notes               map[string]memoryNoteMeta      `json:"notes"`
	Dialogs             map[string]MemoryDialogState   `json:"dialogs"`
	Requests            map[string]memoryRequestRecord `json:"requests"`
	CreatedAt           time.Time                      `json:"created_at"`
}

type memoryManifestFile struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type memoryManifest struct {
	Schema         string               `json:"schema"`
	Generation     string               `json:"generation"`
	GlobalRevision uint64               `json:"global_revision"`
	Files          []memoryManifestFile `json:"files"`
}

type memoryActiveRef struct {
	Schema         string `json:"schema"`
	Generation     string `json:"generation"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

// memoryGeneration is a verified published state. Its notes are not loaded:
// noteText reads and verifies one note at a time from the generation that
// holds it (noteHolder).
type memoryGeneration struct {
	state        memoryState
	manifest     memoryManifest
	manifestHash string
	redacted     bool // state was verified through an authorized redaction descriptor
	// notesFrom is the generation directory holding every note of a schema/1
	// or schema/2 state: the state's own, or its note snapshot. It survives
	// the identity rewrite of an alias (publishedGeneration).
	notesFrom string
	// holders indexes the content receipts of a sparse state by the note
	// revisions their generations hold; it is built on the first note read.
	holders map[memoryNoteKey]string
}

// A path can hold different notes over time once notes move, so a stored
// revision is identified by its path, revision and content hash together.
type memoryNoteKey struct {
	path     string
	revision uint64
	sha256   string
}

// MemoryStore owns one owner's shared note tree and dialog-scoped transient state.
// Construction performs no filesystem access; OFF mode can retain the value
// without starting scans, reads or writes.
type MemoryStore struct {
	mu           *sync.RWMutex
	root         string
	deletionRoot string // host-bound conversation root; never read from a descriptor
	write        func(string, []byte, int64) error
	// notesRead counts note files read and verified, so tests can prove that
	// a read does not re-hash the whole tree.
	notesRead atomic.Int64
}

func NewMemoryStore(directory string) (*MemoryStore, error) {
	if directory == "" {
		return nil, fmt.Errorf("memory directory is required")
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	return newMemoryStoreRoot(filepath.Join(absolute, "smart-memory-v1"))
}

func newMemoryStoreRoot(directory string) (*MemoryStore, error) {
	root, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	lock, _ := memoryStoreLocks.LoadOrStore(strings.ToLower(root), &sync.RWMutex{})
	return &MemoryStore{mu: lock.(*sync.RWMutex), root: root, write: securematerial.AtomicWrite}, nil
}

func memoryError(code, detail string) error { return &Error{Code: code, Detail: detail} }

func memoryHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func validMemoryText(value string, limit int, required bool) bool {
	return utf8.ValidString(value) && len(value) <= limit && (!required || strings.TrimSpace(value) != "")
}

func normalizeMemoryPath(value string, directory bool) (string, error) {
	if !utf8.ValidString(value) || len(value) > maxMemoryPathBytes || strings.Contains(value, "\\") || strings.ContainsAny(value, `<>:"|?*`) {
		return "", memoryError("invalid", "memory path is invalid")
	}
	for _, value := range value {
		if value < 0x20 || value == 0x7f {
			return "", memoryError("invalid", "memory path contains a control character")
		}
	}
	if directory && value == "" {
		return "", nil
	}
	clean := path.Clean(value)
	if clean != value || clean == "." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return "", memoryError("invalid", "memory path is not normalized")
	}
	parts := strings.Split(clean, "/")
	if len(parts) > maxMemoryDepth {
		return "", memoryError("invalid", "memory path exceeds maximum depth")
	}
	reserved := map[string]bool{"con": true, "prn": true, "aux": true, "nul": true, "com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true, "lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > maxMemorySegmentBytes || strings.TrimRight(part, " .") != part {
			return "", memoryError("invalid", "memory path segment is invalid")
		}
		base := strings.ToLower(strings.SplitN(part, ".", 2)[0])
		if reserved[base] {
			return "", memoryError("invalid", "memory path uses a reserved name")
		}
	}
	if !directory && path.Ext(clean) != ".md" {
		return "", memoryError("invalid", "memory notes require a lowercase .md extension")
	}
	return clean, nil
}

func normalizeMemoryProvenance(values []MemoryProvenance) ([]MemoryProvenance, error) {
	if len(values) == 0 || len(values) > maxMemoryProvenance {
		return nil, memoryError("invalid", "memory note provenance is required and bounded")
	}
	seen := map[string]bool{}
	out := append([]MemoryProvenance(nil), values...)
	for _, value := range out {
		if !validMemoryText(value.Kind, 64, true) || !validMemoryText(value.Ref, maxMemoryProvenanceRef, true) || value.SHA256 != "" && !memorySHA256.MatchString(value.SHA256) {
			return nil, memoryError("invalid", "memory note provenance is invalid")
		}
		key := value.Kind + "\n" + value.Ref + "\n" + value.SHA256
		if seen[key] {
			return nil, memoryError("invalid", "memory note provenance is duplicated")
		}
		seen[key] = true
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Ref != out[j].Ref {
			return out[i].Ref < out[j].Ref
		}
		return out[i].SHA256 < out[j].SHA256
	})
	return out, nil
}

func validateMemoryNotePaths(notes map[string]memoryNoteMeta) error {
	paths := make(map[string]bool, len(notes))
	for notePath := range notes {
		folded := strings.ToLower(notePath)
		if paths[folded] {
			return memoryError("conflict", "memory note paths collide by case or file/directory identity")
		}
		paths[folded] = true
	}
	for notePath := range paths {
		parts := strings.Split(notePath, "/")
		for index := 1; index < len(parts); index++ {
			if paths[strings.Join(parts[:index], "/")] {
				return memoryError("conflict", "memory note paths collide by case or file/directory identity")
			}
		}
	}
	return nil
}

// memoryStoredAt returns the path under which the bytes of a moved note are
// stored: the path of the receipt that wrote its content. "" for a note that
// never moved, whose bytes are under its own path.
func memoryStoredAt(meta memoryNoteMeta) string {
	for _, entry := range meta.Provenance {
		if entry.Kind == memoryStoredAtKind && entry.SHA256 == meta.SHA256 {
			return entry.Ref
		}
	}
	return ""
}

// memoryMovedFrom lists the earlier paths of a moved note, newest first. Every
// regroup moves a note one folder deeper, so a longer path is a later one.
func memoryMovedFrom(meta memoryNoteMeta) []string {
	var out []string
	for _, entry := range meta.Provenance {
		if entry.Kind == memoryMovedFromKind && entry.SHA256 == meta.SHA256 {
			out = append(out, entry.Ref)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if depthI, depthJ := strings.Count(out[i], "/"), strings.Count(out[j], "/"); depthI != depthJ {
			return depthI > depthJ
		}
		return out[i] < out[j]
	})
	return out
}

// memoryNoteWasAt reports whether a note's current revision was once stored
// under oldPath: a path it moved from, or the path its bytes stay under.
func memoryNoteWasAt(meta memoryNoteMeta, oldPath string) bool {
	for _, entry := range meta.Provenance {
		if (entry.Kind == memoryMovedFromKind || entry.Kind == memoryStoredAtKind) && entry.Ref == oldPath && entry.SHA256 == meta.SHA256 {
			return true
		}
	}
	return false
}

// memoryMovedProvenance is the provenance of a note moved from oldPath: its
// earlier provenance, every path it moved from and the path its bytes stay
// under. A note whose provenance would exceed maxMemoryProvenance keeps a
// memory_parent link to the revision before the move instead of the earlier
// entries, as a patch does; that revision stays readable through its ref.
func memoryMovedProvenance(active *memoryGeneration, meta memoryNoteMeta, oldPath string) ([]MemoryProvenance, error) {
	origin := memoryStoredAt(meta)
	if origin == "" {
		origin = oldPath
	}
	var kept, moves []MemoryProvenance
	for _, entry := range meta.Provenance {
		switch entry.Kind {
		case memoryStoredAtKind:
		case memoryMovedFromKind:
			moves = append(moves, entry)
		default:
			kept = append(kept, entry)
		}
	}
	moves = append(moves, MemoryProvenance{Kind: memoryMovedFromKind, Ref: oldPath, SHA256: meta.SHA256})
	location := MemoryProvenance{Kind: memoryStoredAtKind, Ref: origin, SHA256: meta.SHA256}
	out := append(append(append([]MemoryProvenance(nil), kept...), moves...), location)
	if len(out) > maxMemoryProvenance {
		parent := MemoryProvenance{Kind: "memory_parent", Ref: encodeMemoryNoteRef(memoryNoteRef{Version: memoryRefVersion, Generation: active.state.Generation,
			ManifestSHA256: active.manifestHash, Path: oldPath, Revision: meta.Revision, SHA256: meta.SHA256}), SHA256: meta.SHA256}
		out = append(append([]MemoryProvenance{parent}, moves...), location)
	}
	return normalizeMemoryProvenance(out)
}

// normalizeMemoryMoves checks entry moves without the tree: normalized paths,
// no entry moved twice or into itself, no two entries moved to one path.
func normalizeMemoryMoves(moves []MemoryEntryMove) error {
	from, to := map[string]bool{}, map[string]bool{}
	for index := range moves {
		move := &moves[index]
		source, sourceErr := normalizeMemoryPath(move.From, true)
		target, targetErr := normalizeMemoryPath(move.To, true)
		folded, foldedTarget := strings.ToLower(source), strings.ToLower(target)
		if sourceErr != nil || targetErr != nil || source != move.From || target != move.To || source == "" || target == "" ||
			folded == foldedTarget || strings.HasPrefix(foldedTarget, folded+"/") || from[folded] || to[foldedTarget] {
			return memoryError("invalid", "memory entry move is invalid, repeated or into itself")
		}
		from[folded], to[foldedTarget] = true, true
	}
	for source := range from {
		for other := range from {
			if strings.HasPrefix(other, source+"/") {
				return memoryError("invalid", "memory entry moves overlap")
			}
		}
	}
	sort.Slice(moves, func(i, j int) bool { return moves[i].From < moves[j].From })
	return nil
}

func memoryRequestKey(dialogID, requestID string) string { return dialogID + "\n" + requestID }

func normalizeMemoryCommit(request MemoryCommitRequest) (MemoryCommitRequest, string, error) {
	if !legacyIDPattern.MatchString(request.RequestID) || !memorySHA256.MatchString(request.InputSHA256) || !sessionName.MatchString(request.DialogID) || len(request.Notes) > maxMemoryMutations {
		return MemoryCommitRequest{}, "", memoryError("invalid", "memory commit identity or bounds are invalid")
	}
	if request.Notes == nil {
		request.Notes = []MemoryNoteMutation{}
	}
	if request.Cache == nil && request.Cursor == nil && request.Route == nil && len(request.Notes) == 0 && len(request.Moves) == 0 {
		return MemoryCommitRequest{}, "", memoryError("invalid", "memory commit contains no changes")
	}
	// The regroup dialog moves entries and keeps its log; it never writes
	// note content, and no other dialog moves entries.
	if request.DialogID == memoryRegroupDialog && len(request.Notes) > 0 || request.DialogID != memoryRegroupDialog && len(request.Moves) > 0 {
		return MemoryCommitRequest{}, "", memoryError("invalid", "memory entry moves belong to the host regroup dialog alone")
	}
	if len(request.Moves) > 0 {
		request.Moves = append([]MemoryEntryMove(nil), request.Moves...)
		if err := normalizeMemoryMoves(request.Moves); err != nil {
			return MemoryCommitRequest{}, "", err
		}
	}
	if request.Cache != nil && !validMemoryText(request.Cache.Text, maxMemoryCacheBytes, false) {
		return MemoryCommitRequest{}, "", memoryError("invalid", "memory cache is invalid or too large")
	}
	if request.Cursor != nil && (request.Cursor.Offset < 0 || !validMemoryText(request.Cursor.SourceRef, 4096, false)) {
		return MemoryCommitRequest{}, "", memoryError("invalid", "memory cursor is invalid")
	}
	if request.Route != nil && (!validMemoryText(request.Route.Provider, 256, true) || !validMemoryText(request.Route.Model, 256, false) ||
		(request.Route.Source != "" && request.Route.Source != "turn" && request.Route.Source != "selected") ||
		request.Route.TurnID != "" && !legacyIDPattern.MatchString(request.Route.TurnID)) {
		return MemoryCommitRequest{}, "", memoryError("invalid", "memory route is invalid")
	}
	paths := map[string]bool{}
	for index := range request.Notes {
		mutation := &request.Notes[index]
		normalized, err := normalizeMemoryPath(mutation.Path, false)
		if err != nil || paths[strings.ToLower(normalized)] {
			return MemoryCommitRequest{}, "", memoryError("invalid", "memory note path is invalid or duplicated")
		}
		paths[strings.ToLower(normalized)] = true
		mutation.Path = normalized
		mutation.Provenance, err = normalizeMemoryProvenance(mutation.Provenance)
		if err != nil {
			return MemoryCommitRequest{}, "", err
		}
		if mutation.ExpectedRevision == 0 {
			if mutation.Patch != nil || !validMemoryText(mutation.Content, maxMemoryNoteBytes, true) {
				return MemoryCommitRequest{}, "", memoryError("invalid", "new memory note requires bounded Markdown content and no patch")
			}
		} else {
			if mutation.Patch == nil || mutation.Content != "" || !validMemoryText(mutation.Patch.Before, maxMemoryNoteBytes, false) ||
				!validMemoryText(mutation.Patch.After, maxMemoryNoteBytes, false) || mutation.Patch.Offset < 0 || !memorySHA256.MatchString(mutation.Patch.Evidence.TextSHA256) ||
				len(mutation.Provenance) >= maxMemoryProvenance {
				return MemoryCommitRequest{}, "", memoryError("invalid", "existing memory note requires an exact bounded patch")
			}
		}
	}
	sort.Slice(request.Notes, func(i, j int) bool { return request.Notes[i].Path < request.Notes[j].Path })
	raw, err := json.Marshal(request)
	if err != nil {
		return MemoryCommitRequest{}, "", err
	}
	return request, memoryHash(raw), nil
}

func (s *MemoryStore) activePath() string { return filepath.Join(s.root, "active.json") }
func (s *MemoryStore) generationPath(id string) string {
	return filepath.Join(s.root, "generations", id)
}

func ensureMemoryDirectory(directory string, create bool) error {
	info, err := os.Lstat(directory)
	if os.IsNotExist(err) && create {
		return os.Mkdir(directory, 0700)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isMemoryReparsePoint(info) {
		return fmt.Errorf("memory path is not a plain directory")
	}
	return nil
}

func ensureMemoryDirectoryTree(root string, relative ...string) error {
	current := root
	if err := ensureMemoryDirectory(current, false); err != nil {
		return err
	}
	for _, part := range relative {
		current = filepath.Join(current, part)
		if err := ensureMemoryDirectory(current, true); err != nil {
			return err
		}
	}
	return nil
}

func decodeMemoryJSON(raw []byte, out any) error {
	unique := json.NewDecoder(bytes.NewReader(raw))
	if _, err := uniqueValue(unique, 0); err != nil {
		return err
	}
	if _, err := unique.Token(); err != io.EOF {
		return fmt.Errorf("memory JSON has trailing content")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("memory JSON has trailing content")
	}
	return nil
}

func (s *MemoryStore) readMemoryFile(filename string, limit int64) ([]byte, error) {
	relative, err := filepath.Rel(s.root, filename)
	if err != nil || relative == "." || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("memory file is outside its owned root")
	}
	current := s.root
	if err := ensureMemoryDirectory(filepath.Dir(current), false); err != nil {
		return nil, err
	}
	if err := ensureMemoryDirectory(current, false); err != nil {
		return nil, err
	}
	parts := strings.Split(filepath.Dir(relative), string(filepath.Separator))
	if len(parts) == 1 && parts[0] == "." {
		parts = nil
	}
	for _, part := range parts {
		current = filepath.Join(current, part)
		if err := ensureMemoryDirectory(current, false); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(filename)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || isMemoryReparsePoint(info) || info.Size() > limit {
		return nil, fmt.Errorf("memory record is not a bounded regular file")
	}
	return securematerial.ReadBounded(filename, limit)
}

func (s *MemoryStore) writeMemoryFile(filename string, raw []byte, limit int64) error {
	if int64(len(raw)) > limit {
		return fmt.Errorf("memory record exceeds %d bytes", limit)
	}
	if err := s.write(filename, raw, limit); err != nil {
		actual, readErr := s.readMemoryFile(filename, limit)
		if readErr == nil && bytes.Equal(actual, raw) {
			return nil
		}
		return fmt.Errorf("persist memory: %w", err)
	}
	return nil
}

func (s *MemoryStore) writeMemoryJSON(filename string, value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return raw, s.writeMemoryFile(filename, raw, maxFileBytes)
}

func emptyMemoryGeneration() *memoryGeneration {
	return &memoryGeneration{state: memoryState{Schema: memoryStoreSchema, Notes: map[string]memoryNoteMeta{}, Dialogs: map[string]MemoryDialogState{}, Requests: map[string]memoryRequestRecord{}}}
}

// noteHolder names the generation directory that holds the bytes of one note
// of this state, and the note path they are stored under. A schema/1 or
// schema/2 state keeps every note under its current path in one directory
// (notesFrom). A sparse state keeps only what its own commit wrote; any other
// note is held by the generation of the content receipt that recorded its
// revision, which retention keeps because it changed notes. A moved note keeps
// its bytes where they were written (memoryStoredAt); receipts of the regroup
// dialog record moves, not content, so they never name a holder.
func (g *memoryGeneration) noteHolder(meta memoryNoteMeta) (string, string, error) {
	if g.state.Schema != memoryStoreSparseSchema {
		if g.notesFrom == "" {
			return "", "", memoryError("storage", fmt.Sprintf("memory note %q has no published copy", meta.Path))
		}
		return g.notesFrom, meta.Path, nil
	}
	return g.contentHolder(meta)
}

// contentHolder names the generation whose commit wrote a note, and the path there.
func (g *memoryGeneration) contentHolder(meta memoryNoteMeta) (string, string, error) {
	if g.holders == nil {
		g.holders = map[memoryNoteKey]string{}
		for key, request := range g.state.Requests {
			if strings.HasPrefix(key, memoryRegroupDialog+"\n") {
				continue
			}
			for _, note := range request.Notes {
				g.holders[memoryNoteKey{note.Path, note.Revision, note.SHA256}] = request.Generation
			}
		}
	}
	stored := meta.Path
	if origin := memoryStoredAt(meta); origin != "" {
		stored = origin
	}
	holder, ok := g.holders[memoryNoteKey{stored, meta.Revision, meta.SHA256}]
	if !ok {
		return "", "", memoryError("storage", fmt.Sprintf("memory note %q revision %d has no published copy", meta.Path, meta.Revision))
	}
	return holder, stored, nil
}

// noteText reads one note from the generation that holds it and verifies it
// against the hash-bound metadata of the verified state that names it. Damage
// is reported at that note only; it is never served. A damaged copy gives way to
// the note as its own commit wrote it.
func (s *MemoryStore) noteText(generation *memoryGeneration, meta memoryNoteMeta) (string, error) {
	holder, stored, err := generation.noteHolder(meta)
	if err != nil {
		return "", err
	}
	text, err := s.storedNoteText(holder, stored, meta)
	if err != nil {
		if origin, first, missing := generation.contentHolder(meta); missing == nil && origin != holder {
			if original, damaged := s.storedNoteText(origin, first, meta); damaged == nil {
				return original, nil
			}
		}
	}
	return text, err
}

func (s *MemoryStore) storedNoteText(holder, stored string, meta memoryNoteMeta) (string, error) {
	if _, err := normalizeMemoryPath(stored, false); err != nil {
		return "", memoryError("storage", fmt.Sprintf("memory note %q names an invalid stored path", meta.Path))
	}
	s.notesRead.Add(1)
	raw, err := s.readMemoryFile(filepath.Join(s.generationPath(holder), "notes", filepath.FromSlash(stored)), maxMemoryNoteBytes)
	if err != nil || int64(len(raw)) != meta.Bytes || memoryHash(raw) != meta.SHA256 || !utf8.Valid(raw) || int64(utf8.RuneCount(raw)) != meta.Runes {
		return "", memoryError("storage", fmt.Sprintf("memory note %q revision %d is missing or differs from its published hash", meta.Path, meta.Revision))
	}
	return string(raw), nil
}

func cloneMemoryDialog(value MemoryDialogState) MemoryDialogState { return value }

func cloneMemoryState(source memoryState) memoryState {
	out := source
	out.Notes = make(map[string]memoryNoteMeta, len(source.Notes))
	for key, value := range source.Notes {
		value.Provenance = append([]MemoryProvenance(nil), value.Provenance...)
		out.Notes[key] = value
	}
	out.Dialogs = make(map[string]MemoryDialogState, len(source.Dialogs))
	for key, value := range source.Dialogs {
		out.Dialogs[key] = cloneMemoryDialog(value)
	}
	out.Requests = make(map[string]memoryRequestRecord, len(source.Requests))
	for key, value := range source.Requests {
		value.Notes = append([]MemoryNoteRevision(nil), value.Notes...)
		out.Requests[key] = value
	}
	return out
}
