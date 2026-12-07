// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

const memoryRedactionSchema = "mdx-memory-state-redaction/1"
const memoryRedactionFile = "state-redaction.json"

var memoryRedactedBlob = regexp.MustCompile(`^state-redacted-[a-f0-9]{64}\.json$`)
var memoryStateTemporary = regexp.MustCompile(`^\.multidex-secret-[0-9]+\.tmp$`)

type memoryRedactionAuthorization struct {
	Root    string   `json:"root"`
	Dialogs []string `json:"dialogs"`
}
type memoryStateRedaction struct {
	ReceiptRoot         string                         `json:"receipt_root"`
	Schema              string                         `json:"schema"`
	Generation          string                         `json:"generation"`
	ManifestSHA256      string                         `json:"manifest_sha256"`
	OriginalStateSHA256 string                         `json:"original_state_sha256"`
	OriginalStateBytes  int64                          `json:"original_state_bytes"`
	StateSHA256         string                         `json:"state_sha256"`
	StateBytes          int64                          `json:"state_bytes"`
	Authorizations      []memoryRedactionAuthorization `json:"authorizations"`
}

func redactedStateName(hash string) string { return "state-redacted-" + hash + ".json" }

func (s *MemoryStore) authorizeDialogRedaction(auth memoryRedactionAuthorization) error {
	store := &diskStore{root: s.dialogDeletionRoot()}
	record, err := store.readSessionDeletion(auth.Root)
	if err != nil || record.Purge == nil || len(auth.Dialogs) == 0 {
		return memoryError("storage", "dialog redaction has no durable deletion authority")
	}
	allowed := map[string]bool{}
	for _, scope := range record.Purge.MemoryDialogs {
		if memoryOwnerStoreRoot(filepath.Dir(s.root), scope.Owner) == s.root {
			allowed[scope.SessionID] = true
		}
	}
	seen := map[string]bool{}
	for _, id := range auth.Dialogs {
		if !allowed[id] || seen[id] {
			return memoryError("storage", "dialog redaction is outside its owner scope")
		}
		seen[id] = true
	}
	return nil
}

// The original manifest still authenticates notes and their historical refs.
// State bytes are explicitly authenticated by the separate deletion receipt;
// they are never represented as matching the original state's digest.
func (s *MemoryStore) readGenerationState(id, manifestHash string, original memoryManifestFile) ([]byte, bool, error) {
	directory := s.generationPath(id)
	raw, err := s.readMemoryFile(filepath.Join(directory, memoryRedactionFile), maxFileBytes)
	if os.IsNotExist(err) {
		raw, err = s.readMemoryFile(filepath.Join(directory, "state.json"), maxFileBytes)
		if err != nil || int64(len(raw)) != original.Bytes || memoryHash(raw) != original.SHA256 {
			return nil, false, memoryError("storage", "memory state differs from manifest")
		}
		return raw, false, nil
	}
	if err != nil {
		return nil, false, memoryError("storage", err.Error())
	}
	var redaction memoryStateRedaction
	if decodeMemoryJSON(raw, &redaction) != nil || redaction.Schema != memoryRedactionSchema || redaction.Generation != id || redaction.ManifestSHA256 != manifestHash || redaction.OriginalStateSHA256 != original.SHA256 || redaction.OriginalStateBytes != original.Bytes || !memorySHA256.MatchString(redaction.StateSHA256) || redaction.StateBytes < 0 || redaction.StateBytes > maxFileBytes || len(redaction.Authorizations) == 0 {
		return nil, false, memoryError("storage", "memory redaction descriptor is invalid")
	}
	if err := s.verifyDialogRedactionReceipt(redaction, memoryHash(raw)); err != nil {
		return nil, false, err
	}
	removed := map[string]bool{}
	for _, auth := range redaction.Authorizations {
		if err := s.authorizeDialogRedaction(auth); err != nil {
			return nil, false, err
		}
		for _, id := range auth.Dialogs {
			if removed[id] {
				return nil, false, memoryError("storage", "duplicate redacted dialog")
			}
			removed[id] = true
		}
	}
	raw, err = s.readMemoryFile(filepath.Join(directory, redactedStateName(redaction.StateSHA256)), maxFileBytes)
	if err != nil || int64(len(raw)) != redaction.StateBytes || memoryHash(raw) != redaction.StateSHA256 {
		return nil, false, memoryError("storage", "redacted state differs from descriptor")
	}
	var state memoryState
	if decodeMemoryJSON(raw, &state) != nil {
		return nil, false, memoryError("storage", "redacted state is invalid")
	}
	for id := range removed {
		if _, exists := state.Dialogs[id]; exists {
			return nil, false, memoryError("storage", "redacted dialog is still present")
		}
	}
	return raw, true, nil
}

// Called after the owner/session scopes are durable. Batch every target in the
// same store. Active is redacted first; later commits clone that clean state.
// Only the owner store lock is held per generation, never admissions/runtime.mu.
func (s *MemoryStore) purgeDialogStates(ctx context.Context, rootID string, ids []string, remove func(string, string) error) error {
	auth := memoryRedactionAuthorization{Root: rootID, Dialogs: append([]string(nil), ids...)}
	sort.Strings(auth.Dialogs)
	if err := s.authorizeDialogRedaction(auth); err != nil {
		return err
	}
	if err := ensureMemoryDirectory(s.root, false); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	j := s.janitor()
	j.work.Lock()
	defer j.work.Unlock()
	s.mu.Lock()
	active, err := s.loadActive()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	activeID := active.state.Generation
	if activeID != "" {
		err = s.redactMemoryGeneration(activeID, auth, remove)
	}
	entries, readErr := os.ReadDir(filepath.Join(s.root, "generations"))
	keep := map[string]bool{active.state.Generation: true, active.state.NotesGeneration: true}
	for _, receipt := range active.state.Requests {
		keep[receipt.Generation] = true
	}
	j.mu.Lock()
	for generation := range j.lastPins.generations {
		keep[generation] = true
	}
	j.mu.Unlock()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if os.IsNotExist(readErr) {
		return nil
	}
	if readErr != nil {
		return readErr
	}
	for _, entry := range entries {
		id := entry.Name()
		if !memoryGenerationName.MatchString(id) || id == activeID {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		err = func() error {
			defer s.mu.Unlock()
			if _, ok := s.ownedGenerationDirectory(id); !ok {
				return memoryError("storage", "memory purge generation is not an owned directory")
			}
			// No commit is in flight under this lock. Unreferenced directories include
			// crash-before-manifest candidates; do not leave their raw cache behind.
			if !keep[id] {
				return remove(s.root, filepath.Join("generations", id))
			}
			return s.redactMemoryGeneration(id, auth, remove)
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

// Store lock and janitor.work held. Candidate -> descriptor -> erase is an
// idempotent privacy transaction; any incomplete erase remains pending.
func (s *MemoryStore) redactMemoryGeneration(id string, auth memoryRedactionAuthorization, remove func(string, string) error) error {
	generation, err := s.loadGeneration(id, "")
	if err != nil {
		return err
	}
	directory := s.generationPath(id)
	var descriptor memoryStateRedaction
	raw, err := s.readMemoryFile(filepath.Join(directory, memoryRedactionFile), maxFileBytes)
	if err == nil {
		if err = decodeMemoryJSON(raw, &descriptor); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	changed := false
	targets := map[string]bool{}
	for _, target := range auth.Dialogs {
		targets[target] = true
	}
	for target := range targets {
		if _, ok := generation.state.Dialogs[target]; ok {
			delete(generation.state.Dialogs, target)
			changed = true
		}
	}
	if changed {
		if descriptor.Schema == "" {
			descriptor = memoryStateRedaction{Schema: memoryRedactionSchema, Generation: id, ManifestSHA256: generation.manifestHash}
			for _, file := range generation.manifest.Files {
				if file.Path == "state.json" {
					descriptor.OriginalStateSHA256 = file.SHA256
					descriptor.OriginalStateBytes = file.Bytes
				}
			}
		}
		existing := map[string]bool{}
		for _, authorization := range descriptor.Authorizations {
			for _, target := range authorization.Dialogs {
				existing[target] = true
			}
		}
		additional := memoryRedactionAuthorization{Root: auth.Root}
		for _, target := range auth.Dialogs {
			if !existing[target] {
				additional.Dialogs = append(additional.Dialogs, target)
			}
		}
		if len(additional.Dialogs) > 0 {
			descriptor.Authorizations = append(descriptor.Authorizations, additional)
		}
		stateRaw, err := json.Marshal(generation.state)
		if err != nil {
			return err
		}
		descriptor.StateSHA256 = memoryHash(stateRaw)
		descriptor.StateBytes = int64(len(stateRaw))
		candidate := filepath.Join(directory, redactedStateName(descriptor.StateSHA256))
		if err := s.writeMemoryFile(candidate, stateRaw, maxFileBytes); err != nil {
			return err
		}
		written, err := s.readMemoryFile(candidate, maxFileBytes)
		if err != nil || memoryHash(written) != descriptor.StateSHA256 {
			return memoryError("storage", "redaction candidate verification failed")
		}
		descriptor.ReceiptRoot = auth.Root
		descriptorRaw, err := json.Marshal(descriptor)
		if err != nil {
			return err
		}
		if err := s.saveDialogRedactionReceipt(descriptor, memoryHash(descriptorRaw)); err != nil {
			return err
		}
		if err := s.writeMemoryFile(filepath.Join(directory, memoryRedactionFile), descriptorRaw, maxFileBytes); err != nil {
			return err
		}
		if _, err := s.loadGeneration(id, generation.manifestHash); err != nil {
			return err
		}
	}
	// A crash may have committed the descriptor before deleting the prior raw
	// or redacted copy. Exact temp names are safe here: no writer owns this lock.
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		obsolete := descriptor.Schema != "" && name == "state.json" || memoryRedactedBlob.MatchString(name) && (descriptor.Schema == "" || name != redactedStateName(descriptor.StateSHA256)) || memoryStateTemporary.MatchString(name)
		if !obsolete {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || isMemoryReparsePoint(info) {
			return fmt.Errorf("memory redaction residual is not a plain file")
		}
		if err := remove(s.root, filepath.Join("generations", id, name)); err != nil {
			return err
		}
	}
	return nil
}

type memoryDialogRedactionReceipt struct {
	Schema           string     `json:"schema"`
	Root             string     `json:"root"`
	Owner            AgentOwner `json:"owner"`
	Generation       string     `json:"generation"`
	ManifestSHA256   string     `json:"manifest_sha256"`
	DescriptorSHA256 string     `json:"descriptor_sha256"`
}

func (s *MemoryStore) dialogDeletionRoot() string {
	if s.deletionRoot != "" {
		return s.deletionRoot
	}
	return filepath.Dir(s.root)
}
func (s *MemoryStore) dialogRedactionReceipt(descriptor memoryStateRedaction, digest string) (memoryDialogRedactionReceipt, error) {
	if !validDeletedSessionID(descriptor.ReceiptRoot) || !memorySHA256.MatchString(digest) {
		return memoryDialogRedactionReceipt{}, memoryError("storage", "invalid redaction receipt identity")
	}
	store := &diskStore{root: s.dialogDeletionRoot()}
	record, err := store.readSessionDeletion(descriptor.ReceiptRoot)
	if err != nil || record.Purge == nil {
		return memoryDialogRedactionReceipt{}, memoryError("storage", "redaction receipt has no intent")
	}
	var owner AgentOwner
	for _, scope := range record.Purge.MemoryDialogs {
		if memoryOwnerStoreRoot(filepath.Dir(s.root), scope.Owner) == s.root {
			owner = scope.Owner
			break
		}
	}
	if !validAgentOwner(owner) {
		return memoryDialogRedactionReceipt{}, memoryError("storage", "redaction receipt has no owner")
	}
	return memoryDialogRedactionReceipt{Schema: "mdx-memory-redaction-receipt/1", Root: descriptor.ReceiptRoot, Owner: owner, Generation: descriptor.Generation, ManifestSHA256: descriptor.ManifestSHA256, DescriptorSHA256: digest}, nil
}
func (s *MemoryStore) verifyDialogRedactionReceipt(descriptor memoryStateRedaction, digest string) error {
	expected, err := s.dialogRedactionReceipt(descriptor, digest)
	if err != nil {
		return err
	}
	directory := filepath.Join(s.dialogDeletionRoot(), "deleted-sessions", "memory-redactions", descriptor.ReceiptRoot)
	for _, path := range []string{s.dialogDeletionRoot(), filepath.Dir(filepath.Dir(directory)), filepath.Dir(directory), directory} {
		if err := ensureMemoryDirectory(path, false); err != nil {
			return memoryError("storage", "redaction receipt directory unavailable")
		}
	}
	var actual memoryDialogRedactionReceipt
	if err := readJSON(filepath.Join(directory, digest+".json"), &actual); err != nil || actual != expected {
		return memoryError("storage", "redaction descriptor has no matching durable receipt")
	}
	return nil
}
func (s *MemoryStore) saveDialogRedactionReceipt(descriptor memoryStateRedaction, digest string) error {
	receipt, err := s.dialogRedactionReceipt(descriptor, digest)
	if err != nil {
		return err
	}
	store := &diskStore{root: s.dialogDeletionRoot(), write: s.write}
	if err := ensureMemoryDirectoryTree(store.deletionDirectory(), "memory-redactions", descriptor.ReceiptRoot); err != nil {
		return err
	}
	path := filepath.Join(store.deletionDirectory(), "memory-redactions", descriptor.ReceiptRoot, digest+".json")
	var existing memoryDialogRedactionReceipt
	if err := readJSON(path, &existing); err == nil {
		if existing != receipt {
			return memoryError("storage", "redaction receipt identity conflict")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return store.commit(path, receipt)
}
