// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"os"
	"path/filepath"
)

// activeForOwnerLocked counts the unfinished operations of the agent that owns
// a conversation: one application must not use up the slots of all others.
func (r *memoryRuntime) activeForOwnerLocked(sessionID string) int {
	if r.sessionOwner == nil {
		return 0
	}
	owner, err := r.sessionOwner(sessionID)
	if err != nil {
		return 0
	}
	active := 0
	for _, operation := range r.operations {
		if memoryOperationTerminal(operation.View.State) {
			continue
		}
		if other, err := r.sessionOwner(operation.View.SessionID); err == nil && other == owner {
			active++
		}
	}
	return active
}

// storeForSessionLocked resolves the host-owned immutable conversation owner,
// never an owner supplied by a model or a note reference. Call under r.mu.
// Main retains the legacy root; every app has its own note tree, revisions and
// receipt chain. Its sessions and delegated children share that app's notes,
// while transient caches/routes/cursors remain indexed by conversation ID.
func (r *memoryRuntime) storeForSessionLocked(sessionID string) (*MemoryStore, error) {
	if r.sessionOwner == nil {
		return nil, memoryError("unavailable", "memory conversation ownership is unavailable")
	}
	owner, err := r.sessionOwner(sessionID)
	if err != nil {
		return nil, err
	}
	if !validAgentOwner(owner) {
		return nil, memoryError("invalid", "memory conversation ownership is invalid")
	}
	if owner == MainAgentOwner() {
		if r.store == nil {
			r.store, err = r.newOwnerStore(MainAgentOwner())
		}
		return r.store, err
	}
	if store := r.ownerStores[owner]; store != nil {
		return store, nil
	}
	// A flat sibling of smart-memory-v1 reuses MemoryStore's plain-directory
	// checks without adding unverified intermediate paths. No files are touched
	// by construction, and a raw app alias can never become a path component.
	store, err := r.newOwnerStore(owner)
	if err != nil {
		return nil, err
	}
	if r.ownerStores == nil {
		r.ownerStores = map[AgentOwner]*MemoryStore{}
	}
	r.ownerStores[owner] = store
	return store, nil
}

func memoryOwnerStoreRoot(directory string, owner AgentOwner) string {
	if owner == MainAgentOwner() {
		return filepath.Join(directory, "smart-memory-v1")
	}
	return filepath.Join(directory, "smart-memory-app-"+memoryHash([]byte(owner.Kind+"\n"+owner.ID)))
}

func newScopedMemoryStore(directory, conversationDirectory string, owner AgentOwner) (*MemoryStore, error) {
	store, err := newMemoryStoreRoot(memoryOwnerStoreRoot(directory, owner))
	if err != nil {
		return nil, err
	}
	if conversationDirectory == "" {
		conversationDirectory = directory
	}
	store.deletionRoot, err = filepath.Abs(conversationDirectory)
	return store, err
}
func (r *memoryRuntime) newOwnerStore(owner AgentOwner) (*MemoryStore, error) {
	return newScopedMemoryStore(r.directory, r.conversationDirectory, owner)
}

// ForgetOwnerMemory deletes the notes of an application's agents, after its
// conversations are gone.
func (s *Service) ForgetOwnerMemory(owner AgentOwner) error {
	if !validAgentOwner(owner) || owner == MainAgentOwner() {
		return &Error{Code: "invalid", Detail: "invalid application owner"}
	}
	if s.memory == nil {
		return nil
	}
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	delete(s.memory.ownerStores, owner)
	return os.RemoveAll(memoryOwnerStoreRoot(s.memory.directory, owner))
}
