// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"fmt"
	"maps"
	"sync"
	"time"
)

const (
	maxSeedStoreBytes int64 = 2 << 20
	maxSeedEntries          = 4096
	// seedResaveAfter keeps a busy pair of modules from rewriting the file on every call.
	seedResaveAfter = 10 * time.Minute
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
	entries, err := loadRecords[Seed](path, maxSeedStoreBytes)
	if err != nil {
		return nil, fmt.Errorf("seed store: %w", err)
	}
	// Versions up to 0.8.8 could save more than they would load.
	dropOldestSeeds(entries)
	return &SeedStore{path: path, entries: entries}, nil
}

func (s *SeedStore) Record(caller, app, tool string) error {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[recordKey(caller, app, tool)]
	if ok && now.Sub(entry.LastSeen).Abs() < seedResaveAfter {
		return nil
	}
	next := maps.Clone(s.entries)
	if !ok {
		entry = Seed{Caller: caller, App: app, Tool: tool, FirstSeen: now}
	}
	entry.LastSeen = now
	next[recordKey(caller, app, tool)] = entry
	dropOldestSeeds(next)
	if err := s.save(next); err != nil {
		return err
	}
	s.entries = next
	return nil
}

func (s *SeedStore) List() []Seed {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sortedRecords(s.entries)
}

func (s *SeedStore) save(snapshot map[string]Seed) error {
	return saveRecords(s.path, maxSeedStoreBytes, snapshot)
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
