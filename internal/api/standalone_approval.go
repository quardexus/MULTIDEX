// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/quardexus/multidex/internal/securematerial"
)

const maxStandaloneApprovalBytes int64 = 1 << 20

type standaloneApproval struct {
	Alias        string `json:"alias"`
	Command      string `json:"command"`
	WorkDir      string `json:"work_dir"`
	ConfigDigest string `json:"config_digest"`
}

type standaloneApprovalStore struct {
	mu      sync.RWMutex
	path    string
	entries map[string]standaloneApproval
}

func openStandaloneApprovalStore(path string) (*standaloneApprovalStore, error) {
	store := &standaloneApprovalStore{path: path, entries: map[string]standaloneApproval{}}
	raw, err := securematerial.ReadBounded(path, maxStandaloneApprovalBytes)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	var saved []standaloneApproval
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&saved); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("standalone approval store must contain one JSON array")
	}
	if len(saved) > 4096 {
		return nil, fmt.Errorf("standalone approval store has too many entries")
	}
	for _, entry := range saved {
		digest, digestErr := hex.DecodeString(entry.ConfigDigest)
		if !moduleNameRe.MatchString(entry.Alias) || strings.TrimSpace(entry.Command) == "" ||
			strings.TrimSpace(entry.WorkDir) == "" || digestErr != nil || len(digest) != sha256.Size {
			return nil, fmt.Errorf("standalone approval store contains an invalid entry")
		}
		if _, exists := store.entries[entry.Alias]; exists {
			return nil, fmt.Errorf("standalone approval store contains duplicate aliases")
		}
		store.entries[entry.Alias] = entry
	}
	return store, nil
}

func cloneStandaloneApprovals(source map[string]standaloneApproval) map[string]standaloneApproval {
	clone := make(map[string]standaloneApproval, len(source)+1)
	for alias, entry := range source {
		clone[alias] = entry
	}
	return clone
}

func (store *standaloneApprovalStore) save(entries map[string]standaloneApproval) error {
	saved := make([]standaloneApproval, 0, len(entries))
	for _, entry := range entries {
		saved = append(saved, entry)
	}
	sort.Slice(saved, func(i, j int) bool { return saved[i].Alias < saved[j].Alias })
	raw, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(store.path, raw, maxStandaloneApprovalBytes)
}

func canonicalStandaloneApproval(alias string, snapshot *moduleRuntimeSnapshot) (standaloneApproval, error) {
	if snapshot == nil || !moduleNameRe.MatchString(alias) || strings.TrimSpace(snapshot.config.Command) == "" || strings.TrimSpace(snapshot.config.WorkDir) == "" {
		return standaloneApproval{}, fmt.Errorf("standalone module requires an alias, command and workdir")
	}
	workDir, err := filepath.Abs(snapshot.config.WorkDir)
	if err != nil {
		return standaloneApproval{}, fmt.Errorf("resolve standalone workdir: %w", err)
	}
	workDir = filepath.Clean(workDir)
	secretKeys := append([]string(nil), snapshot.config.SecretEnvKeys...)
	sort.Strings(secretKeys)
	canonical := struct {
		Schema     int                    `json:"schema"`
		Alias      string                 `json:"alias"`
		Command    string                 `json:"command"`
		Args       []string               `json:"args"`
		Env        map[string]string      `json:"env"`
		SecretKeys []string               `json:"secret_env_keys"`
		WorkDir    string                 `json:"work_dir"`
		Version    string                 `json:"version"`
		Autostart  bool                   `json:"autostart"`
		Frontend   bool                   `json:"frontend"`
		Parameters map[string]interface{} `json:"parameters"`
		Console    interface{}            `json:"console"`
	}{
		Schema: 1, Alias: alias, Command: snapshot.config.Command,
		Args: append([]string(nil), snapshot.config.Args...), Env: cloneStringMap(snapshot.config.Env),
		SecretKeys: secretKeys, WorkDir: workDir, Version: snapshot.config.Version,
		Autostart: snapshot.config.Autostart, Frontend: snapshot.config.Frontend,
		Parameters: cloneAnyMap(snapshot.config.Parameters), Console: snapshot.console,
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return standaloneApproval{}, fmt.Errorf("encode standalone approval: %w", err)
	}
	digest := sha256.Sum256(raw)
	return standaloneApproval{
		Alias: alias, Command: snapshot.config.Command, WorkDir: workDir,
		ConfigDigest: hex.EncodeToString(digest[:]),
	}, nil
}

func (store *standaloneApprovalStore) approve(alias string, snapshot *moduleRuntimeSnapshot) error {
	entry, err := canonicalStandaloneApproval(alias, snapshot)
	if err != nil {
		return err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	next := cloneStandaloneApprovals(store.entries)
	next[alias] = entry
	if err := store.save(next); err != nil {
		return err
	}
	store.entries = next
	return nil
}

func (store *standaloneApprovalStore) validate(alias string, snapshot *moduleRuntimeSnapshot) error {
	observed, err := canonicalStandaloneApproval(alias, snapshot)
	if err != nil {
		return err
	}
	store.mu.RLock()
	approved, ok := store.entries[alias]
	store.mu.RUnlock()
	if !ok || approved.Command != observed.Command || filepath.Clean(approved.WorkDir) != filepath.Clean(observed.WorkDir) || approved.ConfigDigest != observed.ConfigDigest {
		return fmt.Errorf("standalone module %s has no matching explicit protected approval; save its configuration in Multidex to approve it", alias)
	}
	return nil
}

func (store *standaloneApprovalStore) prepareRemove(alias string) (func() error, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	previous, existed := store.entries[alias]
	if !existed {
		return nil, nil
	}
	next := cloneStandaloneApprovals(store.entries)
	delete(next, alias)
	if err := store.save(next); err != nil {
		return nil, err
	}
	store.entries = next
	return func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		restored := cloneStandaloneApprovals(store.entries)
		restored[alias] = previous
		if err := store.save(restored); err != nil {
			return err
		}
		store.entries = restored
		return nil
	}, nil
}
