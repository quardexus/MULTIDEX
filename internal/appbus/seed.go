// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	maxSeedStoreBytes int64 = 2 << 20
	maxSeedEntries          = 4096
)

type Seed struct {
	Caller    string    `json:"caller"`
	App       string    `json:"app"`
	Tool      string    `json:"tool"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

type SeedView struct {
	Seed
	Declared bool `json:"declared"`
	Signed   bool `json:"signed"`
}

// SeedStore is a bounded, payload-free migration record. It is separate
// from the bounded audit journal so a later policy flip cannot forget a
// capability merely because its call rolled out of the journal ring.
type SeedStore struct {
	mu      sync.RWMutex
	path    string
	entries map[string]Seed
}

func NewSeedStore(path string) (*SeedStore, error) {
	store := &SeedStore{path: path, entries: make(map[string]Seed)}
	if path == "" {
		return store, nil
	}
	raw, err := securematerial.ReadBounded(path, maxSeedStoreBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []Seed
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("seed store must contain one JSON array")
	}
	for _, entry := range entries {
		if strings.TrimSpace(entry.Caller) == "" || strings.TrimSpace(entry.App) == "" || strings.TrimSpace(entry.Tool) == "" {
			return nil, fmt.Errorf("seed store contains an empty caller, app, or tool")
		}
		key := seedKey(entry.Caller, entry.App, entry.Tool)
		if _, exists := store.entries[key]; exists {
			return nil, fmt.Errorf("seed store contains duplicate entries")
		}
		store.entries[key] = entry
	}
	// Versions up to 0.8.8 could save more than they would load.
	dropOldestSeeds(store.entries)
	return store, nil
}

func (s *SeedStore) Record(caller, app, tool string) error {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneSeeds(s.entries)
	entry, ok := next[seedKey(caller, app, tool)]
	if !ok {
		entry = Seed{Caller: caller, App: app, Tool: tool, FirstSeen: now}
	}
	entry.LastSeen = now
	next[seedKey(caller, app, tool)] = entry
	dropOldestSeeds(next)
	if err := s.save(next); err != nil {
		return err
	}
	s.entries = next
	return nil
}

func (s *SeedStore) List() []Seed {
	s.mu.RLock()
	out := make([]Seed, 0, len(s.entries))
	for _, entry := range s.entries {
		out = append(out, entry)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		return seedKey(out[i].Caller, out[i].App, out[i].Tool) <
			seedKey(out[j].Caller, out[j].App, out[j].Tool)
	})
	return out
}

func (s *SeedStore) RemoveApp(app string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneSeeds(s.entries)
	for key, entry := range next {
		if entry.Caller == app || strings.HasPrefix(entry.Caller, app+"@") || entry.App == app {
			delete(next, key)
		}
	}
	if err := s.save(next); err != nil {
		return err
	}
	s.entries = next
	return nil
}

func (s *SeedStore) save(snapshot map[string]Seed) error {
	if s.path == "" {
		return nil
	}
	entries := make([]Seed, 0, len(snapshot))
	for _, entry := range snapshot {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		return seedKey(entries[i].Caller, entries[i].App, entries[i].Tool) <
			seedKey(entries[j].Caller, entries[j].App, entries[j].Tool)
	})
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(s.path, raw, maxSeedStoreBytes)
}

func dropOldestSeeds(entries map[string]Seed) {
	for len(entries) > maxSeedEntries {
		oldest := ""
		for key, entry := range entries {
			if oldest == "" || entry.LastSeen.Before(entries[oldest].LastSeen) {
				oldest = key
			}
		}
		delete(entries, oldest)
	}
}

func cloneSeeds(source map[string]Seed) map[string]Seed {
	clone := make(map[string]Seed, len(source)+1)
	for key, seed := range source {
		clone[key] = seed
	}
	return clone
}

func seedKey(caller, app, tool string) string {
	return caller + "\x00" + app + "\x00" + tool
}
