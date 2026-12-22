// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"fmt"
	"maps"
	"sync"
	"time"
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
	consents, err := loadRecords[Consent](path, maxConsentStoreBytes)
	if err != nil {
		return nil, fmt.Errorf("consent store: %w", err)
	}
	return &ConsentStore{path: path, consents: consents}, nil
}

func (s *ConsentStore) Allowed(caller, app, tool string) bool {
	entry, ok := s.Decision(caller, app, tool)
	return ok && entry.Allowed
}

func (s *ConsentStore) Decision(caller, app, tool string) (Consent, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.consents[recordKey(caller, app, tool)]
	return entry, ok
}

func (s *ConsentStore) Set(caller, app, tool string, allowed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.consents)
	next[recordKey(caller, app, tool)] = Consent{
		Caller: caller, App: app, Tool: tool, Allowed: allowed, UpdatedAt: time.Now().UTC(),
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
	return saveRecords(s.path, maxConsentStoreBytes, snapshot)
}
