// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

const maxGrantStoreBytes int64 = 2 << 20

type Grant struct {
	Principal string    `json:"principal"`
	App       string    `json:"app"`
	Tool      string    `json:"tool"`
	Allowed   bool      `json:"allowed"`
	UpdatedAt time.Time `json:"updated_at"`
}

type GrantStore struct {
	mu          sync.RWMutex
	path        string
	grants      map[string]Grant
	permissions *permissionPersistence
}

type PeerExportState string

const (
	PeerExportNone    PeerExportState = "none"
	PeerExportPartial PeerExportState = "partial"
	PeerExportAll     PeerExportState = "all"
)

func NewGrantStore(path string) (*GrantStore, error) {
	grants, err := loadRecords[Grant](path, maxGrantStoreBytes)
	if err != nil {
		return nil, fmt.Errorf("grant store: %w", err)
	}
	return &GrantStore{path: path, grants: grants}, nil
}

func (g *GrantStore) Allowed(principal, app, tool string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return grantAllowed(g.grants, principal, app, tool)
}

func (g *GrantStore) Set(principal, app, tool string, allowed bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	next := maps.Clone(g.grants)
	setGrantDecision(next, principal, app, tool, allowed, time.Now().UTC())
	if err := g.saveSnapshot(next); err != nil {
		return err
	}
	g.grants = next
	return nil
}

// PeerExportState reports the effective export state for one peer capability.
// The aggregate peer principal applies to every current and future remote app;
// grants for peer:<fingerprint>/... apply only to that already-seen caller.
// The whole decision is derived under one read lock so the admin UI never
// renders a mixture of snapshots while a multi-principal revoke is committing.
func (g *GrantStore) PeerExportState(peerPrincipal, app, tool string) PeerExportState {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if grantAllowed(g.grants, peerPrincipal, app, tool) {
		return PeerExportAll
	}
	for principal := range peerFamilyPrincipals(g.grants, peerPrincipal) {
		if grantAllowed(g.grants, principal, app, tool) {
			return PeerExportPartial
		}
	}
	return PeerExportNone
}

// SetPeerExport atomically changes the aggregate export decision. Revocation
// also writes an exact denial for every existing specific principal in the
// peer family: those denials override both exact and wildcard grants already
// present for the remote caller. A single snapshot write makes it impossible
// for persistence to retain only half of the revocation.
func (g *GrantStore) SetPeerExport(peerPrincipal, app, tool string, allowed bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	next := maps.Clone(g.grants)
	updatedAt := time.Now().UTC()
	setGrantDecision(next, peerPrincipal, app, tool, allowed, updatedAt)
	if !allowed {
		for principal := range peerFamilyPrincipals(next, peerPrincipal) {
			setGrantDecision(next, principal, app, tool, false, updatedAt)
		}
	}
	if err := g.saveSnapshot(next); err != nil {
		return err
	}
	g.grants = next
	return nil
}

// RemovePrincipalFamily atomically removes an aggregate principal and all of
// its slash-delimited children. It returns whether durable state changed.
func (g *GrantStore) RemovePrincipalFamily(principal string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	next := maps.Clone(g.grants)
	changed := false
	for key, grant := range next {
		if grant.Principal == principal || strings.HasPrefix(grant.Principal, principal+"/") {
			delete(next, key)
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	if err := g.saveSnapshot(next); err != nil {
		return false, err
	}
	g.grants = next
	return true, nil
}

func (g *GrantStore) List() []Grant {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return sortedRecords(g.grants)
}

func (g *GrantStore) saveSnapshot(snapshot map[string]Grant) error {
	if g.permissions != nil {
		return g.permissions.save(snapshot, nil, nil)
	}
	return saveRecords(g.path, maxGrantStoreBytes, snapshot)
}

func setGrantDecision(snapshot map[string]Grant, principal, app, tool string, allowed bool, updatedAt time.Time) {
	snapshot[recordKey(principal, app, tool)] = Grant{
		Principal: principal, App: app, Tool: tool, Allowed: allowed, UpdatedAt: updatedAt,
	}
}

func grantAllowed(snapshot map[string]Grant, principal, app, tool string) bool {
	if grant, ok := snapshot[recordKey(principal, app, tool)]; ok {
		return grant.Allowed
	}
	if grant, ok := snapshot[recordKey(principal, app, "*")]; ok {
		return grant.Allowed
	}
	return false
}

func peerFamilyPrincipals(snapshot map[string]Grant, aggregate string) map[string]struct{} {
	principals := make(map[string]struct{})
	prefix := aggregate + "/app:"
	for _, grant := range snapshot {
		if strings.HasPrefix(grant.Principal, prefix) {
			principals[grant.Principal] = struct{}{}
		}
	}
	return principals
}
