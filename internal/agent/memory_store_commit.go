// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

func (s *MemoryStore) loadGeneration(id, expectedManifest string) (*memoryGeneration, error) {
	return s.loadMemoryGeneration(id, expectedManifest, true)
}

func (s *MemoryStore) loadMemoryGeneration(id, expectedManifest string, allowSharedNotes bool) (*memoryGeneration, error) {
	if !memoryGenerationName.MatchString(id) || expectedManifest != "" && !memorySHA256.MatchString(expectedManifest) {
		return nil, memoryError("storage", "memory generation identity is invalid")
	}
	directory := s.generationPath(id)
	if err := ensureMemoryDirectory(directory, false); err != nil {
		return nil, memoryError("storage", err.Error())
	}
	manifestRaw, err := s.readMemoryFile(filepath.Join(directory, "manifest.json"), maxFileBytes)
	if err != nil {
		return nil, memoryError("storage", err.Error())
	}
	manifestHash := memoryHash(manifestRaw)
	if expectedManifest != "" && manifestHash != expectedManifest {
		return nil, memoryError("storage", "memory manifest hash differs")
	}
	var manifest memoryManifest
	if decodeMemoryJSON(manifestRaw, &manifest) != nil || manifest.Schema != memoryManifestSchema || manifest.Generation != id || len(manifest.Files) == 0 {
		return nil, memoryError("storage", "memory manifest is invalid")
	}
	files := map[string]memoryManifestFile{}
	previous := ""
	for _, file := range manifest.Files {
		if file.Path <= previous || files[file.Path].Path != "" || !memorySHA256.MatchString(file.SHA256) || file.Bytes < 0 || file.Bytes > maxFileBytes {
			return nil, memoryError("storage", "memory manifest file list is invalid")
		}
		previous, files[file.Path] = file.Path, file
	}
	stateFile, ok := files["state.json"]
	if !ok {
		return nil, memoryError("storage", "memory state is absent from manifest")
	}
	stateRaw, redacted, err := s.readGenerationState(id, manifestHash, stateFile)
	if err != nil {
		return nil, err
	}
	var state memoryState
	if decodeMemoryJSON(stateRaw, &state) != nil || (state.Schema != memoryStoreSchema && state.Schema != memoryStoreLegacySchema && state.Schema != memoryStoreSparseSchema) ||
		state.Generation != id || state.GlobalRevision != manifest.GlobalRevision || state.Notes == nil || state.Dialogs == nil || state.Requests == nil {
		return nil, memoryError("storage", "memory state is invalid")
	}
	if (state.ParentGeneration == "") != (state.ParentManifestSHA256 == "") || state.ParentGeneration != "" && (!memoryGenerationName.MatchString(state.ParentGeneration) || !memorySHA256.MatchString(state.ParentManifestSHA256)) {
		return nil, memoryError("storage", "memory parent generation is invalid")
	}
	sharedNotes := state.NotesGeneration != ""
	if sharedNotes != (state.NotesManifestSHA256 != "") || sharedNotes &&
		(!allowSharedNotes || state.Schema != memoryStoreSchema || state.NotesGeneration == id || !memoryGenerationName.MatchString(state.NotesGeneration) || !memorySHA256.MatchString(state.NotesManifestSHA256)) {
		return nil, memoryError("storage", "memory note snapshot reference is invalid")
	}
	if err := validateMemoryNotePaths(state.Notes); err != nil {
		return nil, memoryError("storage", err.Error())
	}
	for key, dialog := range state.Dialogs {
		if !sessionName.MatchString(key) || dialog.ID != key || dialog.Revision == 0 || dialog.Cache.Revision > dialog.Revision || dialog.Cursor.Revision > dialog.Revision || dialog.Route.Revision > dialog.Revision ||
			!validMemoryText(dialog.Cache.Text, maxMemoryCacheBytes, false) || dialog.Cursor.Offset < 0 || !validMemoryText(dialog.Cursor.SourceRef, 4096, false) ||
			!validMemoryText(dialog.Route.Provider, 256, dialog.Route.Revision > 0) || !validMemoryText(dialog.Route.Model, 256, false) || dialog.UpdatedAt.IsZero() {
			return nil, memoryError("storage", "memory dialog state is invalid")
		}
	}
	requestGenerations := map[string]bool{}
	var own memoryRequestRecord
	ownMoves := false
	for key, request := range state.Requests {
		parts := strings.Split(key, "\n")
		// A content commit records at most maxMemoryMutations notes; a regroup
		// records every note it moved.
		moves := len(parts) == 2 && parts[0] == memoryRegroupDialog
		if len(parts) != 2 || !sessionName.MatchString(parts[0]) || !legacyIDPattern.MatchString(parts[1]) || !memorySHA256.MatchString(request.InputSHA256) ||
			!memorySHA256.MatchString(request.MutationSHA256) || !memoryGenerationName.MatchString(request.Generation) || request.DialogRevision == 0 || !moves && len(request.Notes) > maxMemoryMutations ||
			requestGenerations[request.Generation] || request.Generation == state.Generation && request.ManifestSHA256 != "" || request.Generation != state.Generation && !memorySHA256.MatchString(request.ManifestSHA256) {
			return nil, memoryError("storage", "memory request receipt is invalid")
		}
		requestGenerations[request.Generation] = true
		if request.Generation == state.Generation {
			own, ownMoves = request, moves
		}
		for _, note := range request.Notes {
			if normalized, normalizeErr := normalizeMemoryPath(note.Path, false); normalizeErr != nil || normalized != note.Path || note.Revision == 0 || !memorySHA256.MatchString(note.SHA256) {
				return nil, memoryError("storage", "memory request note receipt is invalid")
			}
		}
	}
	if !requestGenerations[state.Generation] {
		return nil, memoryError("storage", "memory generation has no request receipt")
	}
	// Note metadata is checked here; note bytes are read and verified one note
	// at a time, when a reader needs them (noteText).
	for notePath, meta := range state.Notes {
		normalized, normalizeErr := normalizeMemoryPath(notePath, false)
		if normalizeErr != nil || normalized != notePath || meta.Path != notePath || meta.Revision == 0 || !memorySHA256.MatchString(meta.SHA256) ||
			meta.Bytes < 0 || meta.Bytes > maxMemoryNoteBytes || meta.Runes < 0 || meta.Runes > meta.Bytes {
			return nil, memoryError("storage", "memory note metadata is invalid")
		}
		if _, provenanceErr := normalizeMemoryProvenance(meta.Provenance); provenanceErr != nil {
			return nil, memoryError("storage", "memory note provenance is invalid")
		}
	}
	generation := &memoryGeneration{state: state, manifest: manifest, manifestHash: manifestHash, redacted: redacted}
	switch {
	case sharedNotes:
		published := false
		for _, request := range state.Requests {
			if request.Generation == state.NotesGeneration && request.ManifestSHA256 == state.NotesManifestSHA256 {
				published = true
				break
			}
		}
		if !published || len(files) != 1 || len(state.Notes) == 0 {
			return nil, memoryError("storage", "memory note snapshot is not an owned published generation")
		}
		source, sourceErr := s.loadMemoryGeneration(state.NotesGeneration, state.NotesManifestSHA256, false)
		if sourceErr != nil {
			return nil, sourceErr
		}
		if source.state.Schema == memoryStoreSparseSchema || source.state.GlobalRevision != state.GlobalRevision || !reflect.DeepEqual(source.state.Notes, state.Notes) {
			return nil, memoryError("storage", "memory note snapshot metadata differs")
		}
		generation.notesFrom = source.notesFrom
	case state.Schema == memoryStoreSparseSchema:
		// Exactly the notes whose content this generation's own commit wrote
		// are here; a regroup moves notes and writes none.
		held := own.Notes
		if ownMoves {
			held = nil
		}
		if len(files) != len(held)+1 {
			return nil, memoryError("storage", "memory tree manifest differs")
		}
		for _, note := range held {
			meta, exists := state.Notes[note.Path]
			file, listed := files["notes/"+note.Path]
			if !exists || !listed || meta.Revision != note.Revision || meta.SHA256 != note.SHA256 || file.Bytes != meta.Bytes || file.SHA256 != meta.SHA256 {
				return nil, memoryError("storage", "memory note metadata is invalid")
			}
		}
	default:
		if len(files) != len(state.Notes)+1 {
			return nil, memoryError("storage", "memory tree manifest differs")
		}
		for notePath, meta := range state.Notes {
			if file, listed := files["notes/"+notePath]; !listed || file.Bytes != meta.Bytes || file.SHA256 != meta.SHA256 {
				return nil, memoryError("storage", "memory note metadata is invalid")
			}
		}
		generation.notesFrom = id
	}
	return generation, nil
}

func (s *MemoryStore) loadActive() (*memoryGeneration, error) {
	raw, err := s.readMemoryFile(s.activePath(), maxFileBytes)
	if os.IsNotExist(err) {
		return emptyMemoryGeneration(), nil
	}
	if err != nil {
		return nil, memoryError("storage", err.Error())
	}
	var active memoryActiveRef
	if decodeMemoryJSON(raw, &active) != nil || active.Schema != memoryActiveSchema || !memoryGenerationName.MatchString(active.Generation) || !memorySHA256.MatchString(active.ManifestSHA256) {
		return nil, memoryError("storage", "active memory reference is invalid")
	}
	return s.loadGeneration(active.Generation, active.ManifestSHA256)
}

func (s *MemoryStore) loadPublishedGeneration(id, manifestSHA string) (*memoryGeneration, error) {
	active, err := s.loadActive()
	if err != nil {
		return nil, err
	}
	return s.publishedGeneration(active, id, manifestSHA)
}

func (s *MemoryStore) publishedGeneration(active *memoryGeneration, id, manifestSHA string) (*memoryGeneration, error) {
	if active.state.Generation == "" {
		return nil, memoryError("invalid", "memory generation is not published")
	}
	if active.state.Generation == id {
		if active.manifestHash != manifestSHA {
			return nil, memoryError("invalid", "memory generation hash differs")
		}
		return active, nil
	}
	for _, request := range active.state.Requests {
		if request.Generation != id || request.ManifestSHA256 != manifestSHA {
			continue
		}
		if len(request.Notes) > 0 {
			return s.loadGeneration(id, manifestSHA)
		}
		// A superseded generation that changed no notes keeps no directory
		// (memoryKeptDirectories), and is never opened: its notes are those of
		// its global revision, held byte for byte by another generation. The
		// copy carries this generation's identity, so the sources, refs and
		// page cursors built from it are the ones it would have produced.
		source, err := s.revisionGeneration(active, request.GlobalRevision)
		if err != nil {
			return nil, err
		}
		alias := *source
		alias.state.Generation, alias.manifestHash = id, manifestSHA
		return &alias, nil
	}
	return nil, memoryError("invalid", "memory generation is not in the published chain")
}

// revisionGeneration returns a loaded generation that holds the notes of one
// global revision. Only note changes advance the revision, so every generation
// at a revision holds the same notes: the active generation at that revision,
// or the kept generation whose commit produced it. Revision 0 has no notes.
func (s *MemoryStore) revisionGeneration(active *memoryGeneration, revision uint64) (*memoryGeneration, error) {
	if active.state.GlobalRevision == revision {
		return active, nil
	}
	if revision == 0 {
		return emptyMemoryGeneration(), nil
	}
	for _, request := range active.state.Requests {
		if len(request.Notes) == 0 || request.GlobalRevision != revision || request.Generation == active.state.Generation {
			continue
		}
		generation, err := s.loadGeneration(request.Generation, request.ManifestSHA256)
		if err != nil {
			return nil, err
		}
		if generation.state.GlobalRevision != revision {
			return nil, memoryError("storage", "memory note revision source differs")
		}
		return generation, nil
	}
	return nil, memoryError("storage", "the notes of a published memory revision are unavailable")
}

func memoryNoteSource(generation *memoryGeneration, meta memoryNoteMeta) MemoryNoteSource {
	provenanceRaw, _ := json.Marshal(meta.Provenance)
	return MemoryNoteSource{Ref: encodeMemoryNoteRef(memoryNoteRef{Version: memoryRefVersion, Generation: generation.state.Generation, ManifestSHA256: generation.manifestHash,
		Path: meta.Path, Revision: meta.Revision, SHA256: meta.SHA256}), Path: meta.Path, Revision: meta.Revision, SHA256: meta.SHA256,
		Bytes: meta.Bytes, Runes: meta.Runes, ProvenanceCount: len(meta.Provenance), ProvenanceSHA256: memoryHash(provenanceRaw)}
}

func (s *MemoryStore) Snapshot(dialogID string) (MemorySnapshot, error) {
	if !sessionName.MatchString(dialogID) {
		return MemorySnapshot{}, memoryError("invalid", "memory dialog identity is invalid")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	generation, err := s.loadActive()
	if err != nil {
		return MemorySnapshot{}, err
	}
	out := MemorySnapshot{Generation: generation.state.Generation, ManifestSHA256: generation.manifestHash, GlobalRevision: generation.state.GlobalRevision, NoteCount: len(generation.state.Notes)}
	if dialog, ok := generation.state.Dialogs[dialogID]; ok {
		copyDialog := cloneMemoryDialog(dialog)
		out.Dialog = &copyDialog
	}
	return out, nil
}

func applyMemoryPatch(store *MemoryStore, active *memoryGeneration, meta memoryNoteMeta, old string, patch MemoryNotePatch) (string, error) {
	ref, err := decodeMemoryNoteRef(patch.Evidence.Ref)
	// Evidence read before a regroup names the path the note moved from.
	if err != nil || ref.Path != meta.Path && !memoryNoteWasAt(meta, ref.Path) || ref.Revision != meta.Revision || ref.SHA256 != meta.SHA256 {
		return "", memoryError("conflict", "memory patch evidence refers to a different note revision")
	}
	evidenceGeneration, err := store.noteRefGeneration(active, ref)
	if err != nil {
		return "", err
	}
	evidenceMeta, ok := evidenceGeneration.state.Notes[ref.Path]
	if !ok || evidenceMeta.Revision != ref.Revision || evidenceMeta.SHA256 != ref.SHA256 {
		return "", memoryError("conflict", "memory patch evidence is not an owned published note revision")
	}
	runes := []rune(old)
	if patch.Evidence.Offset < 0 || patch.Evidence.NextOffset < patch.Evidence.Offset || patch.Evidence.NextOffset > int64(len(runes)) ||
		patch.Evidence.NextOffset == patch.Evidence.Offset || patch.Evidence.NextOffset-patch.Evidence.Offset > maxMemoryReadRunes {
		return "", memoryError("invalid", "memory patch evidence window is invalid")
	}
	if patch.Offset < patch.Evidence.Offset {
		return "", memoryError("conflict", "memory patch starts outside the read evidence")
	}
	evidenceText := string(runes[patch.Evidence.Offset:patch.Evidence.NextOffset])
	if memoryHash([]byte(evidenceText)) != patch.Evidence.TextSHA256 {
		return "", memoryError("conflict", "memory patch evidence text differs")
	}
	beforeRunes := []rune(patch.Before)
	end := patch.Offset + int64(len(beforeRunes))
	if end > patch.Evidence.NextOffset || end > int64(len(runes)) || string(runes[patch.Offset:end]) != patch.Before {
		return "", memoryError("conflict", "memory patch old text differs")
	}
	updated := string(runes[:patch.Offset]) + patch.After + string(runes[end:])
	if !validMemoryText(updated, maxMemoryNoteBytes, true) {
		return "", memoryError("invalid", "patched memory note is empty, invalid or too large")
	}
	return updated, nil
}

func memoryReceipt(record memoryRequestRecord, requestID string, replayed bool, manifestSHA string) MemoryCommitReceipt {
	return MemoryCommitReceipt{RequestID: requestID, InputSHA256: record.InputSHA256, MutationSHA256: record.MutationSHA256, Generation: record.Generation,
		ManifestSHA256: manifestSHA, GlobalRevision: record.GlobalRevision, DialogRevision: record.DialogRevision,
		Notes: append([]MemoryNoteRevision(nil), record.Notes...), Durable: true, Replayed: replayed}
}

// publishedManifestSHA answers a replay from the published receipt alone: once
// superseded, a generation that changed no notes keeps no directory, and the
// receipt in the verified active state is what proves the commit.
func publishedManifestSHA(active *memoryGeneration, generationID string) (string, error) {
	if active.state.Generation == generationID {
		return active.manifestHash, nil
	}
	for _, request := range active.state.Requests {
		if request.Generation == generationID && request.ManifestSHA256 != "" {
			return request.ManifestSHA256, nil
		}
	}
	return "", memoryError("storage", "committed memory generation is unavailable")
}

// memorySparseLayout reports whether the next generation is written sparse:
// once a store has outgrown what older binaries held (memorySelfContainedNotes,
// memorySelfContainedBytes), once it was regrouped or holds a damaged note
// (forced), and ever after a sparse generation, since older binaries refuse that
// store from then on. A
// sparse state must find every note's bytes in the generation of a content
// receipt recording its stored revision. Every commit records the revisions it
// writes and retention keeps those receipts, so this holds; a state where it
// does not is written self-contained instead, and a regroup is refused.
func memorySparseLayout(active, next memoryState, notesChanged, forced bool) bool {
	sparse := forced || active.Schema == memoryStoreSparseSchema
	if !sparse && notesChanged {
		var total int64
		for _, meta := range next.Notes {
			total += meta.Bytes
		}
		sparse = len(next.Notes) > memorySelfContainedNotes || total > memorySelfContainedBytes
	}
	if !sparse {
		return false
	}
	probe := memoryGeneration{state: next}
	probe.state.Schema = memoryStoreSparseSchema
	for _, meta := range next.Notes {
		if _, _, err := probe.noteHolder(meta); err != nil {
			return false
		}
	}
	return true
}

// applyMemoryMoves renames the notes of each moved entry in state, keeping
// their revision and content, and returns their new revisions for the
// receipt. A folder entry moves with every note below it, matched without
// case; deeper segments keep their own spelling.
func applyMemoryMoves(state *memoryState, active *memoryGeneration, moves []MemoryEntryMove) ([]MemoryNoteRevision, error) {
	type planned struct {
		from, to string
		meta     memoryNoteMeta
	}
	var plan []planned
	for _, move := range moves {
		folded := strings.ToLower(move.From)
		depth := strings.Count(move.From, "/") + 1
		matched := 0
		for notePath, meta := range state.Notes {
			if lower := strings.ToLower(notePath); lower != folded && !strings.HasPrefix(lower, folded+"/") {
				continue
			}
			parts := strings.Split(notePath, "/")
			target := move.To
			if len(parts) > depth {
				target += "/" + strings.Join(parts[depth:], "/")
			}
			if normalized, err := normalizeMemoryPath(target, false); err != nil || normalized != target {
				return nil, memoryError("invalid", fmt.Sprintf("moving %q to %q would leave note %q at an invalid path", move.From, move.To, notePath))
			}
			plan = append(plan, planned{notePath, target, meta})
			matched++
		}
		if matched == 0 {
			return nil, memoryError("conflict", fmt.Sprintf("memory entry %q to move is absent", move.From))
		}
	}
	for _, item := range plan {
		delete(state.Notes, item.from)
	}
	revisions := make([]MemoryNoteRevision, 0, len(plan))
	for _, item := range plan {
		if _, exists := state.Notes[item.to]; exists {
			return nil, memoryError("conflict", fmt.Sprintf("memory note %q already exists", item.to))
		}
		provenance, err := memoryMovedProvenance(active, item.meta, item.from)
		if err != nil {
			return nil, err
		}
		meta := item.meta
		meta.Path, meta.Provenance = item.to, provenance
		state.Notes[item.to] = meta
		revisions = append(revisions, MemoryNoteRevision{Path: item.to, Revision: meta.Revision, SHA256: meta.SHA256})
	}
	sort.Slice(revisions, func(i, j int) bool { return revisions[i].Path < revisions[j].Path })
	return revisions, nil
}

// memoryMovedNote finds the note a patch names by a path it moved from: the
// one whose current revision was at oldPath with that revision and hash.
func memoryMovedNote(notes map[string]memoryNoteMeta, oldPath string, revision uint64, sha string) (memoryNoteMeta, bool) {
	var found memoryNoteMeta
	matches := 0
	for _, meta := range notes {
		if meta.Revision == revision && meta.SHA256 == sha && memoryNoteWasAt(meta, oldPath) {
			found, matches = meta, matches+1
		}
	}
	return found, matches == 1
}

// Commit publishes one request. Callers that own memory operations use
// commitRetaining so that receipts those operations still need stay.
func (s *MemoryStore) Commit(input MemoryCommitRequest) (MemoryCommitReceipt, error) {
	return s.commitRetaining(input, memoryCommitPins{})
}

// commitRetaining publishes one request and forgets the receipts that no
// retention rule keeps (retainMemoryRequests); pins keep the receipts that
// unfinished operations still need. Only after the new state is published are
// the directories it no longer needs (memoryKeptDirectories) removed, in the
// background: those of forgotten receipts and of superseded generations.
func (s *MemoryStore) commitRetaining(input MemoryCommitRequest, pins memoryCommitPins) (MemoryCommitReceipt, error) {
	request, mutationHash, err := normalizeMemoryCommit(input)
	if err != nil {
		return MemoryCommitReceipt{}, err
	}
	s.mu.Lock()
	receipt, removable, err := s.commitLocked(request, mutationHash, pins)
	s.mu.Unlock()
	if err != nil {
		return MemoryCommitReceipt{}, err
	}
	s.scheduleGenerationRemoval(removable)
	s.scheduleSweep(time.Now())
	return receipt, nil
}

func (s *MemoryStore) commitLocked(request MemoryCommitRequest, mutationHash string, pins memoryCommitPins) (MemoryCommitReceipt, []string, error) {
	active, err := s.loadActive()
	if err != nil {
		return MemoryCommitReceipt{}, nil, err
	}
	key := memoryRequestKey(request.DialogID, request.RequestID)
	if existing, ok := active.state.Requests[key]; ok {
		if existing.InputSHA256 != request.InputSHA256 || existing.MutationSHA256 != mutationHash {
			return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory request_id belongs to different input or changes")
		}
		manifestSHA, manifestErr := publishedManifestSHA(active, existing.Generation)
		if manifestErr != nil {
			return MemoryCommitReceipt{}, nil, manifestErr
		}
		return memoryReceipt(existing, request.RequestID, true, manifestSHA), nil, nil
	}
	if request.ExpectedGlobalRevision != active.state.GlobalRevision {
		return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory global revision changed")
	}
	dialog, exists := active.state.Dialogs[request.DialogID]
	if !exists {
		dialog = MemoryDialogState{ID: request.DialogID}
	}
	if dialog.Revision != request.ExpectedDialogRevision {
		return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory dialog revision changed")
	}
	nextState := cloneMemoryState(active.state)
	if active.state.Generation != "" {
		foundActiveReceipt := false
		for requestKey, existing := range nextState.Requests {
			if existing.Generation == active.state.Generation {
				existing.ManifestSHA256 = active.manifestHash
				nextState.Requests[requestKey] = existing
				foundActiveReceipt = true
				break
			}
		}
		if !foundActiveReceipt {
			return MemoryCommitReceipt{}, nil, memoryError("storage", "active memory generation has no request receipt")
		}
	}
	if request.Cache != nil {
		if request.Cache.ExpectedRevision != dialog.Cache.Revision {
			return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory cache revision changed")
		}
		dialog.Cache = MemoryCacheState{Revision: dialog.Cache.Revision + 1, Text: request.Cache.Text}
	}
	if request.Cursor != nil {
		if request.Cursor.ExpectedRevision != dialog.Cursor.Revision || dialog.Cursor.SourceRef == request.Cursor.SourceRef && request.Cursor.Offset < dialog.Cursor.Offset {
			return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory cursor revision changed or moved backwards")
		}
		dialog.Cursor = MemoryCursorState{Revision: dialog.Cursor.Revision + 1, SourceRef: request.Cursor.SourceRef, Offset: request.Cursor.Offset}
	}
	if request.Route != nil {
		if request.Route.ExpectedRevision != dialog.Route.Revision {
			return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory route revision changed")
		}
		dialog.Route = MemoryRouteState{Revision: dialog.Route.Revision + 1, Provider: request.Route.Provider, Model: request.Route.Model,
			Source: request.Route.Source, TurnID: request.Route.TurnID}
	}
	noteRevisions := make([]MemoryNoteRevision, 0, len(request.Notes))
	changed := make(map[string]string, len(request.Notes))
	if len(request.Moves) > 0 {
		moved, err := applyMemoryMoves(&nextState, active, request.Moves)
		if err != nil {
			return MemoryCommitReceipt{}, nil, err
		}
		noteRevisions = moved
	}
	for _, mutation := range request.Notes {
		meta, present := nextState.Notes[mutation.Path]
		var content string
		if mutation.ExpectedRevision == 0 {
			// A create never fails for a crowded folder; a regroup follows.
			if present {
				return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory note already exists")
			}
			meta = memoryNoteMeta{Path: mutation.Path, Revision: 1, Provenance: append([]MemoryProvenance(nil), mutation.Provenance...)}
			content = mutation.Content
		} else {
			if !present {
				// A patch prepared before a regroup names the path the note
				// moved from; its evidence still binds the same revision.
				if evidence, refErr := decodeMemoryNoteRef(mutation.Patch.Evidence.Ref); refErr == nil {
					meta, present = memoryMovedNote(nextState.Notes, mutation.Path, mutation.ExpectedRevision, evidence.SHA256)
				}
			}
			if !present || meta.Revision != mutation.ExpectedRevision {
				return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory note revision changed")
			}
			if _, already := changed[meta.Path]; already {
				return MemoryCommitReceipt{}, nil, memoryError("conflict", "memory note revision changed")
			}
			old, readErr := s.noteText(active, meta)
			if readErr != nil {
				return MemoryCommitReceipt{}, nil, readErr
			}
			updated, patchErr := applyMemoryPatch(s, active, meta, old, *mutation.Patch)
			if patchErr != nil {
				return MemoryCommitReceipt{}, nil, patchErr
			}
			provenance := append([]MemoryProvenance(nil), mutation.Provenance...)
			provenance = append(provenance, MemoryProvenance{Kind: "memory_parent", Ref: mutation.Patch.Evidence.Ref, SHA256: meta.SHA256})
			provenance, provenanceErr := normalizeMemoryProvenance(provenance)
			if provenanceErr != nil {
				return MemoryCommitReceipt{}, nil, provenanceErr
			}
			content, meta.Provenance, meta.Revision = updated, provenance, meta.Revision+1
		}
		changed[meta.Path] = content
		meta.Bytes, meta.Runes, meta.SHA256 = int64(len(content)), int64(utf8.RuneCountInString(content)), memoryHash([]byte(content))
		nextState.Notes[meta.Path] = meta
		noteRevisions = append(noteRevisions, MemoryNoteRevision{Path: meta.Path, Revision: meta.Revision, SHA256: meta.SHA256})
	}
	if err := validateMemoryNotePaths(nextState.Notes); err != nil {
		return MemoryCommitReceipt{}, nil, err
	}
	if len(request.Notes) > 0 || len(request.Moves) > 0 {
		nextState.GlobalRevision++
	}
	dialog.ID, dialog.Revision, dialog.UpdatedAt = request.DialogID, dialog.Revision+1, time.Now().UTC()
	nextState.Dialogs[request.DialogID] = dialog
	suffix, err := newID()
	if err != nil {
		return MemoryCommitReceipt{}, nil, err
	}
	generationID := "generation-" + suffix
	nextState.Schema, nextState.Generation, nextState.CreatedAt = memoryStoreSchema, generationID, time.Now().UTC()
	nextState.ParentGeneration, nextState.ParentManifestSHA256 = active.state.Generation, active.manifestHash
	nextState.NotesGeneration, nextState.NotesManifestSHA256 = "", ""
	record := memoryRequestRecord{InputSHA256: request.InputSHA256, MutationSHA256: mutationHash, Generation: generationID,
		GlobalRevision: nextState.GlobalRevision, DialogRevision: dialog.Revision, Notes: noteRevisions}
	nextState.Requests[key] = record
	// The layout: a sparse generation holds only the notes whose content it
	// writes; a self-contained one, in the format older binaries read, holds
	// them all or names the note snapshot of a commit that changed none. A
	// regroup is always sparse: moved notes stay stored where they were.
	sparse := memorySparseLayout(active.state, nextState, len(request.Notes) > 0, len(request.Moves) > 0)
	// Unchanged notes copied into a self-contained generation are read and
	// verified before anything is written. A damaged one is not copied: the
	// sparse layout leaves it where it is, and the other notes stay usable.
	contents := make(map[string]string, len(changed))
	for notePath, text := range changed {
		contents[notePath] = text
	}
	if !sparse && len(request.Notes) > 0 {
		for notePath, meta := range nextState.Notes {
			if _, ok := changed[notePath]; ok {
				continue
			}
			text, readErr := s.noteText(active, meta)
			if readErr != nil {
				if sparse = memorySparseLayout(active.state, nextState, true, true); !sparse {
					return MemoryCommitReceipt{}, nil, readErr
				}
				break
			}
			contents[notePath] = text
		}
	}
	if len(request.Moves) > 0 && !sparse {
		return MemoryCommitReceipt{}, nil, memoryError("storage", "the notes to regroup are not all located; nothing was moved")
	}
	if sparse {
		nextState.Schema = memoryStoreSparseSchema
	} else if len(request.Notes) == 0 && len(nextState.Notes) > 0 {
		nextState.NotesGeneration, nextState.NotesManifestSHA256 = active.state.NotesGeneration, active.state.NotesManifestSHA256
		if nextState.NotesGeneration == "" {
			nextState.NotesGeneration, nextState.NotesManifestSHA256 = active.state.Generation, active.manifestHash
		}
	}
	// The forgotten generations stay on disk until this state is published:
	// a failed publication leaves the previous state, which names them.
	forgotten := retainMemoryRequests(&nextState, pins)
	var held []string // the notes this generation's directory holds
	switch {
	case nextState.Schema == memoryStoreSparseSchema:
		for notePath := range changed {
			held = append(held, notePath)
		}
	case nextState.NotesGeneration == "":
		for notePath := range nextState.Notes {
			held = append(held, notePath)
		}
	}
	sort.Strings(held)
	directory := s.generationPath(generationID)
	if err := ensureMemoryDirectory(filepath.Dir(s.root), false); err != nil {
		return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
	}
	if err := ensureMemoryDirectory(filepath.Dir(filepath.Dir(directory)), true); err != nil && !os.IsExist(err) {
		return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
	}
	if err := ensureMemoryDirectory(filepath.Dir(directory), true); err != nil && !os.IsExist(err) {
		return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
	}
	if err := os.Mkdir(directory, 0700); err != nil {
		return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
	}
	files := make([]memoryManifestFile, 0, len(held)+1)
	for _, notePath := range held {
		raw := []byte(contents[notePath])
		filename := filepath.Join(directory, "notes", filepath.FromSlash(notePath))
		relativeDirectory := filepath.Dir(filepath.FromSlash(notePath))
		directoryParts := []string{"notes"}
		if relativeDirectory != "." {
			directoryParts = append(directoryParts, strings.Split(relativeDirectory, string(filepath.Separator))...)
		}
		if err := ensureMemoryDirectoryTree(directory, directoryParts...); err != nil {
			return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
		}
		if err := s.writeMemoryFile(filename, raw, maxMemoryNoteBytes); err != nil {
			return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
		}
		files = append(files, memoryManifestFile{Path: "notes/" + notePath, Bytes: int64(len(raw)), SHA256: memoryHash(raw)})
	}
	stateRaw, err := s.writeMemoryJSON(filepath.Join(directory, "state.json"), nextState)
	if err != nil {
		return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
	}
	files = append(files, memoryManifestFile{Path: "state.json", Bytes: int64(len(stateRaw)), SHA256: memoryHash(stateRaw)})
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	manifest := memoryManifest{Schema: memoryManifestSchema, Generation: generationID, GlobalRevision: nextState.GlobalRevision, Files: files}
	manifestRaw, err := s.writeMemoryJSON(filepath.Join(directory, "manifest.json"), manifest)
	if err != nil {
		return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
	}
	manifestHash := memoryHash(manifestRaw)
	// Verify the candidate before publishing it: its state, and every note
	// file this commit wrote, read back. Notes it did not write are verified
	// copies already published.
	candidate, err := s.loadGeneration(generationID, manifestHash)
	if err != nil {
		return MemoryCommitReceipt{}, nil, err
	}
	for _, notePath := range held {
		if _, err := s.noteText(candidate, nextState.Notes[notePath]); err != nil {
			return MemoryCommitReceipt{}, nil, err
		}
	}
	activeRef := memoryActiveRef{Schema: memoryActiveSchema, Generation: generationID, ManifestSHA256: manifestHash}
	if _, err := s.writeMemoryJSON(s.activePath(), activeRef); err != nil {
		return MemoryCommitReceipt{}, nil, memoryError("storage", err.Error())
	}
	// Published. Besides the forgotten generations, the superseded active one,
	// a superseded note snapshot and generations pinned until now lose their
	// directories unless the new state still needs them.
	keep := memoryKeptDirectories(nextState, pins)
	janitor := s.janitor()
	janitor.mu.Lock()
	candidates := []string{active.state.Generation, active.state.NotesGeneration}
	for generation := range janitor.lastPins.generations {
		candidates = append(candidates, generation)
	}
	janitor.lastPins = pins
	janitor.mu.Unlock()
	removable := forgotten
	for _, generation := range candidates {
		if generation != "" && !keep[generation] {
			removable = append(removable, generation)
		}
	}
	return memoryReceipt(record, request.RequestID, false, manifestHash), removable, nil
}
