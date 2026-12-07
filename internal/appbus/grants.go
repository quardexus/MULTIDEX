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
	store := &GrantStore{path: path, grants: make(map[string]Grant)}
	if path == "" {
		return store, nil
	}
	raw, err := securematerial.ReadBounded(path, maxGrantStoreBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	var grants []Grant
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&grants); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("grant store must contain one JSON array")
	}
	for _, grant := range grants {
		if strings.TrimSpace(grant.Principal) == "" || strings.TrimSpace(grant.App) == "" || strings.TrimSpace(grant.Tool) == "" {
			return nil, fmt.Errorf("grant store contains an empty principal, app, or tool")
		}
		key := grantKey(grant.Principal, grant.App, grant.Tool)
		if _, exists := store.grants[key]; exists {
			return nil, fmt.Errorf("grant store contains duplicate decision for %q", key)
		}
		store.grants[key] = grant
	}
	return store, nil
}

func (g *GrantStore) Allowed(principal, app, tool string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if grant, ok := g.grants[grantKey(principal, app, tool)]; ok {
		return grant.Allowed
	}
	if grant, ok := g.grants[grantKey(principal, app, "*")]; ok {
		return grant.Allowed
	}
	return false
}

func (g *GrantStore) Set(principal, app, tool string, allowed bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	next := cloneGrants(g.grants)
	next[grantKey(principal, app, tool)] = Grant{
		Principal: principal, App: app, Tool: tool, Allowed: allowed, UpdatedAt: time.Now().UTC(),
	}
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
	next := cloneGrants(g.grants)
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
	next := cloneGrants(g.grants)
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
	out := make([]Grant, 0, len(g.grants))
	for _, grant := range g.grants {
		out = append(out, grant)
	}
	sort.Slice(out, func(i, j int) bool {
		return grantKey(out[i].Principal, out[i].App, out[i].Tool) <
			grantKey(out[j].Principal, out[j].App, out[j].Tool)
	})
	return out
}

func (g *GrantStore) RemoveApp(app string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	next := cloneGrants(g.grants)
	for key, grant := range next {
		if grant.App == app || grant.Principal == "app:"+app || strings.HasPrefix(grant.Principal, "app:"+app+"@") {
			delete(next, key)
		}
	}
	if err := g.saveSnapshot(next); err != nil {
		return err
	}
	g.grants = next
	return nil
}

func (g *GrantStore) saveSnapshot(snapshot map[string]Grant) error {
	if g.permissions != nil {
		return g.permissions.save(snapshot, nil, nil)
	}
	if g.path == "" {
		return nil
	}
	grants := listGrants(snapshot)
	raw, err := json.MarshalIndent(grants, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(g.path, raw, maxGrantStoreBytes)
}

func listGrants(snapshot map[string]Grant) []Grant {
	grants := make([]Grant, 0, len(snapshot))
	for _, grant := range snapshot {
		grants = append(grants, grant)
	}
	sort.Slice(grants, func(i, j int) bool {
		return grantKey(grants[i].Principal, grants[i].App, grants[i].Tool) <
			grantKey(grants[j].Principal, grants[j].App, grants[j].Tool)
	})
	return grants
}

func cloneGrants(source map[string]Grant) map[string]Grant {
	clone := make(map[string]Grant, len(source)+1)
	for key, grant := range source {
		clone[key] = grant
	}
	return clone
}

func setGrantDecision(snapshot map[string]Grant, principal, app, tool string, allowed bool, updatedAt time.Time) {
	snapshot[grantKey(principal, app, tool)] = Grant{
		Principal: principal, App: app, Tool: tool, Allowed: allowed, UpdatedAt: updatedAt,
	}
}

func grantAllowed(snapshot map[string]Grant, principal, app, tool string) bool {
	if grant, ok := snapshot[grantKey(principal, app, tool)]; ok {
		return grant.Allowed
	}
	if grant, ok := snapshot[grantKey(principal, app, "*")]; ok {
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

func grantKey(principal, app, tool string) string {
	return principal + "\x00" + app + "\x00" + tool
}
