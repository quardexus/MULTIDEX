// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const memoryTokenSchema = "mdx-agent-memory-token/1"

type memoryNoteRef struct {
	Schema         string `json:"schema"`
	Kind           string `json:"kind"`
	Version        int    `json:"version"`
	Generation     string `json:"generation"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Path           string `json:"path"`
	Revision       uint64 `json:"revision"`
	SHA256         string `json:"sha256"`
}

type memoryPageCursor struct {
	Schema         string `json:"schema"`
	Kind           string `json:"kind"`
	Version        int    `json:"version"`
	Generation     string `json:"generation"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Prefix         string `json:"prefix,omitempty"`
	Depth          int    `json:"depth,omitempty"`
	Index          int    `json:"index,omitempty"`
	Query          string `json:"query,omitempty"`
	PathIndex      int    `json:"path_index,omitempty"`
	ByteOffset     int    `json:"byte_offset,omitempty"`
	RuneOffset     int64  `json:"rune_offset,omitempty"`
	Ref            string `json:"ref,omitempty"`
}

func encodeMemoryToken(value any) string {
	raw, _ := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeMemoryToken(value string, out any) error {
	if value == "" || len(value) > 8192 {
		return memoryError("invalid", "memory reference or cursor is invalid")
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil {
		return memoryError("invalid", "memory reference or cursor is invalid")
	}
	if err := decodeMemoryJSON(raw, out); err != nil {
		return memoryError("invalid", "memory reference or cursor is invalid")
	}
	return nil
}

func encodeMemoryNoteRef(ref memoryNoteRef) string {
	ref.Schema, ref.Kind = memoryTokenSchema, "note"
	return encodeMemoryToken(ref)
}

func decodeMemoryNoteRef(value string) (memoryNoteRef, error) {
	var ref memoryNoteRef
	if err := decodeMemoryToken(value, &ref); err != nil || ref.Schema != memoryTokenSchema || ref.Kind != "note" || ref.Version != memoryRefVersion ||
		!memoryGenerationName.MatchString(ref.Generation) || !memorySHA256.MatchString(ref.ManifestSHA256) || !memorySHA256.MatchString(ref.SHA256) || ref.Revision == 0 {
		return memoryNoteRef{}, memoryError("invalid", "memory note reference is invalid")
	}
	normalized, err := normalizeMemoryPath(ref.Path, false)
	if err != nil || normalized != ref.Path {
		return memoryNoteRef{}, memoryError("invalid", "memory note reference path is invalid")
	}
	return ref, nil
}

func (s *MemoryStore) resolveMemoryRef(value string) (*memoryGeneration, memoryNoteMeta, error) {
	ref, err := decodeMemoryNoteRef(value)
	if err != nil {
		return nil, memoryNoteMeta{}, err
	}
	active, err := s.loadActive()
	if err != nil {
		return nil, memoryNoteMeta{}, err
	}
	generation, err := s.noteRefGeneration(active, ref)
	if err != nil {
		return nil, memoryNoteMeta{}, err
	}
	meta, ok := generation.state.Notes[ref.Path]
	if !ok || meta.Revision != ref.Revision || meta.SHA256 != ref.SHA256 {
		return nil, memoryNoteMeta{}, memoryError("invalid", "memory note reference does not match its published generation")
	}
	return generation, meta, nil
}

// noteRefGeneration returns the published generation a note ref names. When
// that generation was pruned with its forgotten receipt, a kept generation
// that holds the same path, revision and sha256 answers instead: note
// revisions are immutable and every note-changing receipt is kept, so the
// bytes are identical. The copy carries the ref's own generation and manifest,
// so sources and cursors built from it reproduce the original ref. A ref to a
// generation that is still published but with another hash stays an error.
func (s *MemoryStore) noteRefGeneration(active *memoryGeneration, ref memoryNoteRef) (*memoryGeneration, error) {
	generation, err := s.publishedGeneration(active, ref.Generation, ref.ManifestSHA256)
	if err == nil || active.state.Generation == "" || active.state.Generation == ref.Generation {
		return generation, err
	}
	for _, request := range active.state.Requests {
		if request.Generation == ref.Generation {
			return nil, err
		}
	}
	holds := func(candidate *memoryGeneration) bool {
		meta, ok := candidate.state.Notes[ref.Path]
		return ok && meta.Revision == ref.Revision && meta.SHA256 == ref.SHA256
	}
	source := active
	if !holds(active) {
		source = nil
		for _, request := range active.state.Requests {
			recorded := false
			for _, note := range request.Notes {
				recorded = recorded || note.Path == ref.Path && note.Revision == ref.Revision && note.SHA256 == ref.SHA256
			}
			if !recorded || request.Generation == active.state.Generation {
				continue
			}
			candidate, loadErr := s.publishedGeneration(active, request.Generation, request.ManifestSHA256)
			if loadErr != nil {
				return nil, loadErr
			}
			if !holds(candidate) {
				return nil, memoryError("storage", "memory note receipt differs from its generation")
			}
			source = candidate
			break
		}
	}
	if source == nil {
		return nil, err
	}
	alias := *source
	alias.state.Generation, alias.manifestHash = ref.Generation, ref.ManifestSHA256
	return &alias, nil
}

func memoryTreeEntries(generation *memoryGeneration, prefix string, depth int) []MemoryTreeEntry {
	directories := map[string]bool{}
	entries := make([]MemoryTreeEntry, 0, len(generation.state.Notes))
	for notePath, meta := range generation.state.Notes {
		relative := notePath
		if prefix != "" {
			if !strings.HasPrefix(notePath, prefix+"/") {
				continue
			}
			relative = strings.TrimPrefix(notePath, prefix+"/")
		}
		parts := strings.Split(relative, "/")
		directoryLevels := len(parts) - 1
		if directoryLevels > depth {
			directoryLevels = depth
		}
		for index := 1; index <= directoryLevels; index++ {
			directory := strings.Join(parts[:index], "/")
			if prefix != "" {
				directory = prefix + "/" + directory
			}
			directories[directory] = true
		}
		if len(parts) <= depth {
			source := memoryNoteSource(generation, meta)
			entries = append(entries, MemoryTreeEntry{Path: notePath, Kind: "note", Source: &source, MovedFrom: memoryMovedFrom(meta)})
		}
	}
	for directory := range directories {
		entries = append(entries, MemoryTreeEntry{Path: directory, Kind: "directory"})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Path != entries[j].Path {
			return entries[i].Path < entries[j].Path
		}
		return entries[i].Kind < entries[j].Kind
	})
	return entries
}

// selectionTree pins the whole bounded tree for a host-owned memory operation.
// Public Tree pages include long immutable refs and fit a 6 KiB reply; passing
// only that first page to the selector silently made later notes unreachable.
// The host retains the refs and sends compact, bounded metadata pages instead.
func (s *MemoryStore) selectionTree() (MemoryTreePage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	generation, err := s.loadActive()
	if err != nil {
		return MemoryTreePage{}, err
	}
	return MemoryTreePage{Generation: generation.state.Generation, GlobalRevision: generation.state.GlobalRevision,
		Depth: maxMemoryDepth, Entries: memoryTreeEntries(generation, "", maxMemoryDepth), Complete: true}, nil
}

// activeGeneration loads the published generation without reading a note.
func (s *MemoryStore) activeGeneration() (*memoryGeneration, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadActive()
}

// verifiedNoteText reads and verifies one note of a loaded generation.
func (s *MemoryStore) verifiedNoteText(generation *memoryGeneration, meta memoryNoteMeta) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.noteText(generation, meta)
}

// statusSnapshot is Snapshot of one dialog together with the regroup log, from
// one load of the published state.
func (s *MemoryStore) statusSnapshot(dialogID string) (MemorySnapshot, []MemoryRegroupRecord, error) {
	if !sessionName.MatchString(dialogID) {
		return MemorySnapshot{}, nil, memoryError("invalid", "memory dialog identity is invalid")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	generation, err := s.loadActive()
	if err != nil {
		return MemorySnapshot{}, nil, err
	}
	out := MemorySnapshot{Generation: generation.state.Generation, ManifestSHA256: generation.manifestHash, GlobalRevision: generation.state.GlobalRevision, NoteCount: len(generation.state.Notes)}
	if dialog, ok := generation.state.Dialogs[dialogID]; ok {
		copyDialog := cloneMemoryDialog(dialog)
		out.Dialog = &copyDialog
	}
	return out, parseMemoryRegroupLog(generation.state.Dialogs[memoryRegroupDialog].Cache.Text), nil
}

// pinnedGeneration loads one published generation, an operation's pinned
// base, for folder-by-folder selection. No note is read.
func (s *MemoryStore) pinnedGeneration(generation, manifestSHA string) (*memoryGeneration, error) {
	if generation == "" {
		return emptyMemoryGeneration(), nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadPublishedGeneration(generation, manifestSHA)
}

func (s *MemoryStore) Tree(prefix, cursor string, depth, limit int) (MemoryTreePage, error) {
	if depth <= 0 || depth > maxMemoryDepth {
		return MemoryTreePage{}, memoryError("invalid", "memory tree depth is invalid")
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		return MemoryTreePage{}, memoryError("invalid", "memory tree page limit exceeds 100")
	}
	normalized, err := normalizeMemoryPath(prefix, true)
	if err != nil || normalized != prefix {
		return MemoryTreePage{}, memoryError("invalid", "memory tree prefix is invalid")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var generation *memoryGeneration
	index := 0
	if cursor == "" {
		generation, err = s.loadActive()
	} else {
		var decoded memoryPageCursor
		if err = decodeMemoryToken(cursor, &decoded); err == nil {
			if decoded.Schema != memoryTokenSchema || decoded.Kind != "tree" || decoded.Version != memoryRefVersion || decoded.Prefix != prefix || decoded.Depth != depth || decoded.Index < 0 {
				err = memoryError("invalid", "memory tree cursor does not match the request")
			} else {
				generation, err = s.loadPublishedGeneration(decoded.Generation, decoded.ManifestSHA256)
				index = decoded.Index
			}
		}
	}
	if err != nil {
		return MemoryTreePage{}, err
	}
	entries := memoryTreeEntries(generation, prefix, depth)
	if index > len(entries) {
		return MemoryTreePage{}, memoryError("invalid", "memory tree cursor position is invalid")
	}
	out := MemoryTreePage{Generation: generation.state.Generation, GlobalRevision: generation.state.GlobalRevision, Prefix: prefix, Depth: depth, Entries: []MemoryTreeEntry{}}
	for index < len(entries) && len(out.Entries) < limit {
		candidate := out
		candidate.Entries = append(append([]MemoryTreeEntry(nil), out.Entries...), entries[index])
		candidate.Complete = index+1 == len(entries)
		if !candidate.Complete {
			candidate.NextCursor = encodeMemoryToken(memoryPageCursor{Schema: memoryTokenSchema, Kind: "tree", Version: memoryRefVersion, Generation: generation.state.Generation,
				ManifestSHA256: generation.manifestHash, Prefix: prefix, Depth: depth, Index: index + 1})
		}
		raw, _ := json.Marshal(candidate)
		if len(raw) > maxMemoryReplyBytes {
			if len(out.Entries) == 0 {
				return MemoryTreePage{}, memoryError("exhausted", "one memory tree entry exceeds the response bound")
			}
			break
		}
		out, index = candidate, index+1
	}
	out.Complete = index == len(entries)
	if out.Complete {
		out.NextCursor = ""
	} else {
		out.NextCursor = encodeMemoryToken(memoryPageCursor{Schema: memoryTokenSchema, Kind: "tree", Version: memoryRefVersion, Generation: generation.state.Generation,
			ManifestSHA256: generation.manifestHash, Prefix: prefix, Depth: depth, Index: index})
	}
	return out, nil
}

func (s *MemoryStore) Read(ref string, offset int64, limit int) (MemoryReadWindow, error) {
	window, _, err := s.ReadNote(ref, offset, limit)
	return window, err
}

// ReadNote is Read that also returns the earlier paths of a regrouped note,
// newest first, so a reader sees where the note was.
func (s *MemoryStore) ReadNote(ref string, offset int64, limit int) (MemoryReadWindow, []string, error) {
	if offset < 0 {
		return MemoryReadWindow{}, nil, memoryError("invalid", "memory read offset is invalid")
	}
	if limit <= 0 {
		limit = 2048
	}
	if limit > maxMemoryReadRunes {
		return MemoryReadWindow{}, nil, memoryError("invalid", fmt.Sprintf("memory read limit exceeds %d runes", maxMemoryReadRunes))
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	generation, meta, err := s.resolveMemoryRef(ref)
	if err != nil {
		return MemoryReadWindow{}, nil, err
	}
	window, err := s.readWindow(generation, meta, ref, offset, limit)
	return window, memoryMovedFrom(meta), err
}

func (s *MemoryStore) readWindow(generation *memoryGeneration, meta memoryNoteMeta, ref string, offset int64, limit int) (MemoryReadWindow, error) {
	text, err := s.noteText(generation, meta)
	if err != nil {
		return MemoryReadWindow{}, err
	}
	runes := []rune(text)
	if offset > int64(len(runes)) {
		return MemoryReadWindow{}, memoryError("invalid", "memory read offset exceeds note length")
	}
	end := offset + int64(limit)
	if end > int64(len(runes)) {
		end = int64(len(runes))
	}
	for {
		text := string(runes[offset:end])
		out := MemoryReadWindow{Source: memoryNoteSource(generation, meta), Text: text, Offset: offset, NextOffset: end, Total: int64(len(runes)),
			Evidence: MemoryReadEvidence{Ref: ref, Offset: offset, NextOffset: end, TextSHA256: memoryHash([]byte(text))}}
		raw, _ := json.Marshal(out)
		if len(raw) <= maxMemoryReplyBytes {
			if end == offset && offset < int64(len(runes)) {
				return MemoryReadWindow{}, memoryError("exhausted", "memory read metadata leaves no room for content")
			}
			return out, nil
		}
		if end == offset {
			return MemoryReadWindow{}, memoryError("exhausted", "memory read metadata exceeds the response bound")
		}
		end--
	}
}

// Provenance pages the complete immutable provenance set for one pinned note
// revision. MemoryNoteSource carries its count and hash so callers can verify
// that all pages came from the same source without inflating every tree/read
// response.
func (s *MemoryStore) Provenance(ref, cursor string, limit int) (MemoryProvenancePage, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > maxMemoryProvenance {
		return MemoryProvenancePage{}, memoryError("invalid", "memory provenance page limit exceeds 32")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	generation, meta, err := s.resolveMemoryRef(ref)
	if err != nil {
		return MemoryProvenancePage{}, err
	}
	index := 0
	var runeOffset int64
	if cursor != "" {
		var decoded memoryPageCursor
		if err := decodeMemoryToken(cursor, &decoded); err != nil {
			return MemoryProvenancePage{}, err
		}
		if decoded.Schema != memoryTokenSchema || decoded.Kind != "provenance" || decoded.Version != memoryRefVersion || decoded.Ref != ref || decoded.Index < 0 || decoded.RuneOffset < 0 ||
			decoded.Generation != generation.state.Generation || decoded.ManifestSHA256 != generation.manifestHash {
			return MemoryProvenancePage{}, memoryError("invalid", "memory provenance cursor does not match the note")
		}
		index, runeOffset = decoded.Index, decoded.RuneOffset
	}
	if index > len(meta.Provenance) || index == len(meta.Provenance) && runeOffset != 0 {
		return MemoryProvenancePage{}, memoryError("invalid", "memory provenance cursor position is invalid")
	}
	out := MemoryProvenancePage{Source: memoryNoteSource(generation, meta), Entries: []MemoryProvenanceWindow{}}
	for index < len(meta.Provenance) && len(out.Entries) < limit {
		entry := meta.Provenance[index]
		runes := []rune(entry.Ref)
		if runeOffset > int64(len(runes)) {
			return MemoryProvenancePage{}, memoryError("invalid", "memory provenance cursor offset is invalid")
		}
		end := int64(len(runes))
		if end-runeOffset > maxMemoryReadRunes {
			end = runeOffset + maxMemoryReadRunes
		}
		accepted := false
		for end > runeOffset {
			window := MemoryProvenanceWindow{Index: index, Kind: entry.Kind, SHA256: entry.SHA256, Ref: string(runes[runeOffset:end]), Offset: runeOffset,
				NextOffset: end, Total: int64(len(runes)), RefSHA256: memoryHash([]byte(entry.Ref))}
			nextIndex, nextOffset := index, end
			if end == int64(len(runes)) {
				nextIndex, nextOffset = index+1, 0
			}
			candidate := out
			candidate.Entries = append(append([]MemoryProvenanceWindow(nil), out.Entries...), window)
			candidate.Complete = nextIndex == len(meta.Provenance)
			if !candidate.Complete {
				candidate.NextCursor = encodeMemoryToken(memoryPageCursor{Schema: memoryTokenSchema, Kind: "provenance", Version: memoryRefVersion,
					Generation: generation.state.Generation, ManifestSHA256: generation.manifestHash, Ref: ref, Index: nextIndex, RuneOffset: nextOffset})
			}
			raw, _ := json.Marshal(candidate)
			if len(raw) <= maxMemoryReplyBytes {
				out, index, runeOffset, accepted = candidate, nextIndex, nextOffset, true
				break
			}
			end--
		}
		if !accepted {
			if len(out.Entries) == 0 {
				return MemoryProvenancePage{}, memoryError("exhausted", "memory provenance metadata leaves no room for one rune")
			}
			break
		}
	}
	out.Complete = index == len(meta.Provenance) && runeOffset == 0
	if out.Complete {
		out.NextCursor = ""
	} else {
		out.NextCursor = encodeMemoryToken(memoryPageCursor{Schema: memoryTokenSchema, Kind: "provenance", Version: memoryRefVersion,
			Generation: generation.state.Generation, ManifestSHA256: generation.manifestHash, Ref: ref, Index: index, RuneOffset: runeOffset})
	}
	return out, nil
}

func memorySearchExcerpt(content string, startByte, endByte int) string {
	runes := []rune(content)
	startRune := utf8.RuneCountInString(content[:startByte])
	endRune := startRune + utf8.RuneCountInString(content[startByte:endByte])
	left, right := startRune-40, endRune+40
	if left < 0 {
		left = 0
	}
	if right > len(runes) {
		right = len(runes)
	}
	return string(runes[left:right])
}

func (s *MemoryStore) Search(query, cursor string, limit int) (MemorySearchPage, error) {
	if !validMemoryText(query, 512, true) {
		return MemorySearchPage{}, memoryError("invalid", "memory search query is invalid")
	}
	if limit <= 0 {
		limit = maxMemorySearchMatches
	}
	if limit > maxMemorySearchMatches {
		return MemorySearchPage{}, memoryError("invalid", "memory search match limit exceeds 20")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var generation *memoryGeneration
	pathIndex, byteOffset := 0, 0
	var err error
	if cursor == "" {
		generation, err = s.loadActive()
	} else {
		var decoded memoryPageCursor
		if err = decodeMemoryToken(cursor, &decoded); err == nil {
			if decoded.Schema != memoryTokenSchema || decoded.Kind != "search" || decoded.Version != memoryRefVersion || decoded.Query != query || decoded.PathIndex < 0 || decoded.ByteOffset < 0 {
				err = memoryError("invalid", "memory search cursor does not match the request")
			} else {
				generation, err = s.loadPublishedGeneration(decoded.Generation, decoded.ManifestSHA256)
				pathIndex, byteOffset = decoded.PathIndex, decoded.ByteOffset
			}
		}
	}
	if err != nil {
		return MemorySearchPage{}, err
	}
	paths := make([]string, 0, len(generation.state.Notes))
	for notePath := range generation.state.Notes {
		paths = append(paths, notePath)
	}
	sort.Strings(paths)
	if pathIndex > len(paths) {
		return MemorySearchPage{}, memoryError("invalid", "memory search cursor position is invalid")
	}
	out := MemorySearchPage{Generation: generation.state.Generation, GlobalRevision: generation.state.GlobalRevision, Query: query, Matches: []MemorySearchMatch{}}
	queryBytes := []byte(query)
	content, loaded, notesRead := "", -1, 0
	for pathIndex < len(paths) && out.ScannedBytes < maxMemorySearchBytes && len(out.Matches) < limit {
		meta := generation.state.Notes[paths[pathIndex]]
		if int64(byteOffset) == meta.Bytes {
			pathIndex++
			byteOffset = 0
			continue
		}
		if int64(byteOffset) > meta.Bytes {
			return MemorySearchPage{}, memoryError("invalid", "memory search cursor is not on a UTF-8 boundary")
		}
		if loaded != pathIndex {
			// Notes are read and verified one at a time, and one page reads a
			// bounded number of them; its cursor continues at the next.
			if notesRead == maxMemorySearchNotes {
				break
			}
			text, err := s.noteText(generation, meta)
			if err != nil {
				candidate := out
				candidate.Unreadable = append(append([]string(nil), out.Unreadable...), meta.Path)
				raw, _ := json.Marshal(candidate)
				if len(out.Unreadable) == maxMemorySearchUnreadable || len(raw) > maxMemoryReplyBytes-1024 { // room for the cursor
					break
				}
				out, notesRead = candidate, notesRead+1
				pathIndex, byteOffset = pathIndex+1, 0
				continue
			}
			content, loaded, notesRead = text, pathIndex, notesRead+1
		}
		if byteOffset > 0 && !utf8.RuneStart(content[byteOffset]) {
			return MemorySearchPage{}, memoryError("invalid", "memory search cursor is not on a UTF-8 boundary")
		}
		remaining := int(maxMemorySearchBytes - out.ScannedBytes)
		if remaining <= len(queryBytes)-1 {
			break
		}
		end := byteOffset + remaining - (len(queryBytes) - 1)
		if end > len(content) {
			end = len(content)
		} else {
			for end > byteOffset && end < len(content) && !utf8.RuneStart(content[end]) {
				end--
			}
			if end == byteOffset {
				break
			}
		}
		searchEnd := end + len(queryBytes) - 1
		if searchEnd > len(content) {
			searchEnd = len(content)
		}
		position := byteOffset
		for position < searchEnd && len(out.Matches) < limit {
			relative := bytes.Index([]byte(content[position:searchEnd]), queryBytes)
			if relative < 0 {
				out.ScannedBytes += int64(searchEnd - position)
				position = end
				break
			}
			start := position + relative
			if start >= end {
				out.ScannedBytes += int64(searchEnd - position)
				position = end
				break
			}
			finish := start + len(queryBytes)
			match := MemorySearchMatch{Source: memoryNoteSource(generation, meta), Offset: int64(utf8.RuneCountInString(content[:start])),
				End: int64(utf8.RuneCountInString(content[:finish])), Excerpt: memorySearchExcerpt(content, start, finish)}
			candidate := out
			candidate.Matches = append(append([]MemorySearchMatch(nil), out.Matches...), match)
			candidate.ScannedBytes += int64(finish - position)
			candidate.NextCursor = encodeMemoryToken(memoryPageCursor{Schema: memoryTokenSchema, Kind: "search", Version: memoryRefVersion, Generation: generation.state.Generation,
				ManifestSHA256: generation.manifestHash, Query: query, PathIndex: pathIndex, ByteOffset: finish})
			raw, _ := json.Marshal(candidate)
			if len(raw) > maxMemoryReplyBytes {
				if len(out.Matches) == 0 {
					return MemorySearchPage{}, memoryError("exhausted", "one memory search match exceeds the response bound")
				}
				out.ScannedBytes += int64(start - position)
				out.NextCursor = encodeMemoryToken(memoryPageCursor{Schema: memoryTokenSchema, Kind: "search", Version: memoryRefVersion, Generation: generation.state.Generation,
					ManifestSHA256: generation.manifestHash, Query: query, PathIndex: pathIndex, ByteOffset: start})
				return out, nil
			}
			out = candidate
			position = finish
			if len(out.Matches) == limit || out.ScannedBytes >= maxMemorySearchBytes {
				out.NextCursor = encodeMemoryToken(memoryPageCursor{Schema: memoryTokenSchema, Kind: "search", Version: memoryRefVersion, Generation: generation.state.Generation,
					ManifestSHA256: generation.manifestHash, Query: query, PathIndex: pathIndex, ByteOffset: position})
				return out, nil
			}
			if position >= end {
				break
			}
		}
		if position < end {
			out.ScannedBytes += int64(end - position)
			position = end
		}
		byteOffset = position
		if byteOffset == len(content) {
			pathIndex++
			byteOffset = 0
		}
	}
	out.Complete = pathIndex == len(paths)
	if out.Complete {
		out.NextCursor = ""
	} else if out.NextCursor == "" || len(out.Matches) < limit {
		out.NextCursor = encodeMemoryToken(memoryPageCursor{Schema: memoryTokenSchema, Kind: "search", Version: memoryRefVersion, Generation: generation.state.Generation,
			ManifestSHA256: generation.manifestHash, Query: query, PathIndex: pathIndex, ByteOffset: byteOffset})
	}
	return out, nil
}
