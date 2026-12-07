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

const maxConsentStoreBytes int64 = 2 << 20

// Consent is the durable human decision for one declared app-to-app write
// capability. Package signatures prove authorship; they never imply consent.
type Consent struct {
	Caller    string    `json:"caller"`
	App       string    `json:"app"`
	Tool      string    `json:"tool"`
	Allowed   bool      `json:"allowed"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ConsentView struct {
	Consent
	Effects       string `json:"side_effects"`
	Why           string `json:"why,omitempty"`
	Decided       bool   `json:"decided"`
	Pending       bool   `json:"pending"`
	PolicyBlocked bool   `json:"policy_blocked"`
	Reason        string `json:"reason,omitempty"`
}

type ConsentStore struct {
	mu          sync.RWMutex
	path        string
	consents    map[string]Consent
	permissions *permissionPersistence
}

func NewConsentStore(path string) (*ConsentStore, error) {
	store := &ConsentStore{path: path, consents: make(map[string]Consent)}
	if path == "" {
		return store, nil
	}
	raw, err := securematerial.ReadBounded(path, maxConsentStoreBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []Consent
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("consent store must contain one JSON array")
	}
	for _, entry := range entries {
		if strings.TrimSpace(entry.Caller) == "" || strings.TrimSpace(entry.App) == "" || strings.TrimSpace(entry.Tool) == "" {
			return nil, fmt.Errorf("consent store contains an empty caller, app, or tool")
		}
		key := consentKey(entry.Caller, entry.App, entry.Tool)
		if _, exists := store.consents[key]; exists {
			return nil, fmt.Errorf("consent store contains duplicate decisions")
		}
		store.consents[key] = entry
	}
	return store, nil
}

func (s *ConsentStore) Allowed(caller, app, tool string) bool {
	entry, ok := s.Decision(caller, app, tool)
	return ok && entry.Allowed
}

func (s *ConsentStore) Decision(caller, app, tool string) (Consent, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.consents[consentKey(caller, app, tool)]
	return entry, ok
}

func (s *ConsentStore) Set(caller, app, tool string, allowed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneConsents(s.consents)
	next[consentKey(caller, app, tool)] = Consent{
		Caller: caller, App: app, Tool: tool, Allowed: allowed, UpdatedAt: time.Now().UTC(),
	}
	if err := s.save(next); err != nil {
		return err
	}
	s.consents = next
	return nil
}

func (s *ConsentStore) RemoveApp(app string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneConsents(s.consents)
	for key, entry := range next {
		if entry.Caller == app || strings.HasPrefix(entry.Caller, app+"@") || entry.App == app {
			delete(next, key)
		}
	}
	if err := s.save(next); err != nil {
		return err
	}
	s.consents = next
	return nil
}

func (s *ConsentStore) save(snapshot map[string]Consent) error {
	if s.permissions != nil {
		return s.permissions.save(nil, snapshot, nil)
	}
	if s.path == "" {
		return nil
	}
	entries := make([]Consent, 0, len(snapshot))
	for _, entry := range snapshot {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		return consentKey(entries[i].Caller, entries[i].App, entries[i].Tool) <
			consentKey(entries[j].Caller, entries[j].App, entries[j].Tool)
	})
	raw, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(s.path, raw, maxConsentStoreBytes)
}

func cloneConsents(source map[string]Consent) map[string]Consent {
	clone := make(map[string]Consent, len(source)+1)
	for key, consent := range source {
		clone[key] = consent
	}
	return clone
}

func consentKey(caller, app, tool string) string {
	return caller + "\x00" + app + "\x00" + tool
}
