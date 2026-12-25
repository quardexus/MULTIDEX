// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"
)

var ErrPermissionBundleChanged = errors.New("permission bundle changed; refresh before deciding")

// A host may hold its package receipt store read-locked while the bundle is
// reviewed/committed. The returned lookups must use this immutable snapshot,
// not recursively acquire that store's lock.
type PermissionIdentityView struct {
	Lineage    AppLineage
	Identity   func(string) string
	Release    func()
	policyMode string
}

type PermissionBundleItem struct {
	Kind        string                 `json:"kind"`
	Caller      string                 `json:"caller,omitempty"`
	Principal   string                 `json:"principal,omitempty"`
	App         string                 `json:"app"`
	Tool        string                 `json:"tool"`
	Title       string                 `json:"title,omitempty"`
	SideEffects string                 `json:"side_effects,omitempty"`
	Why         string                 `json:"why,omitempty"`
	RequestID   string                 `json:"request_id,omitempty"`
	Reason      string                 `json:"reason,omitempty"`
	Details     map[string]interface{} `json:"details,omitempty"`
}

type PermissionBundle struct {
	App        string                 `json:"app"`
	Title      string                 `json:"title"`
	Version    string                 `json:"version"`
	Signed     bool                   `json:"signed"`
	PolicyMode string                 `json:"policy_mode"`
	Revision   string                 `json:"revision"`
	Items      []PermissionBundleItem `json:"items"`
	Blocked    []PermissionBundleItem `json:"blocked"`
}

// permissionView excludes identity rotation and single-decision writes. The
// original registry remains read-locked until commit; a private immutable copy
// permits normal capability resolution without recursively taking its lock.
// Store locks follow the identity-rotation order. The coordinator never takes
// these locks itself, including when legacy single-store methods persist.
func (b *Bus) permissionView(fn func(*Registry, map[string]bool, PermissionIdentityView) error) error {
	b.identityGate.RLock()
	defer b.identityGate.RUnlock()
	b.grantNoticeMu.Lock()
	defer b.grantNoticeMu.Unlock()
	b.grants.mu.Lock()
	defer b.grants.mu.Unlock()
	b.consents.mu.Lock()
	defer b.consents.mu.Unlock()
	current := map[string]bool{}
	for key, entry := range b.grantRequests {
		current[key] = b.grantRequestCurrent(entry, time.Now())
	}
	identity := PermissionIdentityView{Lineage: b.appLineage, Identity: b.appIdentity}
	if b.permissionIdentitySnapshot != nil {
		identity = b.permissionIdentitySnapshot()
		if identity.Release != nil {
			defer identity.Release()
		}
	}
	b.policyMu.RLock()
	defer b.policyMu.RUnlock()
	identity.policyMode = b.policyMode
	b.registry.mu.RLock()
	defer b.registry.mu.RUnlock()
	view := NewRegistry(nil)
	for name, entry := range b.registry.apps {
		view.apps[name] = cloneApp(entry)
	}
	return fn(view, current, identity)
}

func (b *Bus) PermissionBundles() []PermissionBundle { return b.permissionBundles(true) }

// PendingBundles are the same bundles without revisions: a list only counts
// their items, and a revision covers every contract an application may call.
func (b *Bus) PendingBundles() []PermissionBundle { return b.permissionBundles(false) }

func (b *Bus) permissionBundles(revisions bool) []PermissionBundle {
	out := []PermissionBundle{}
	_ = b.permissionView(func(registry *Registry, current map[string]bool, identity PermissionIdentityView) error {
		for _, app := range registry.List() {
			bundle, ok := b.permissionBundleLocked(registry, current, identity, app.Name, revisions)
			if ok && (len(bundle.Items) > 0 || len(bundle.Blocked) > 0) {
				out = append(out, bundle)
			}
		}
		return nil
	})
	return out
}

func bundleItemKey(item PermissionBundleItem) string {
	return item.Kind + "\x00" + item.Principal + "\x00" + item.Caller + "\x00" + item.App + "\x00" + item.Tool
}

func (b *Bus) permissionBundleLocked(registry *Registry, current map[string]bool, identityView PermissionIdentityView, name string, withRevision bool) (PermissionBundle, bool) {
	caller, ok := registry.Describe(name)
	if !ok {
		return PermissionBundle{}, false
	}
	scope := func(app string) string {
		if identityView.Lineage != nil {
			if lineage := strings.TrimSpace(identityView.Lineage(app)); lineage != "" {
				return app + "@" + lineage
			}
		}
		return app
	}
	scoped := scope(name)
	mode, principal := identityView.policyMode, "app:"+scoped
	bundle := PermissionBundle{App: name, Title: caller.Title, Version: caller.Version, Signed: caller.Signed, PolicyMode: mode, Items: []PermissionBundleItem{}, Blocked: []PermissionBundleItem{}}
	items, blocked := map[string]PermissionBundleItem{}, map[string]PermissionBundleItem{}
	targets := map[string]bool{name: true}
	addBlocked := func(item PermissionBundleItem, reason string) {
		item.Kind = "blocked"
		item.Reason = reason
		blocked[bundleItemKey(item)] = item
	}
	add := func(item PermissionBundleItem) {
		key := bundleItemKey(item)
		if previous, exists := items[key]; exists && previous.Why != "" {
			item.Why = previous.Why
		}
		items[key] = item
	}
	decisions := sortedRecords(b.grants.grants)
	grantUndecided := func(app, tool string) bool {
		_, exact := b.grants.grants[recordKey(principal, app, tool)]
		_, wildcard := b.grants.grants[recordKey(principal, app, "*")]
		return !exact && !wildcard
	}
	if caller.API != nil {
		for _, use := range caller.API.Uses {
			targets[use.App] = true
			tools := []string{}
			for _, tool := range use.Tools {
				if tool != "*" {
					tools = append(tools, tool)
					continue
				}
				// Existing wildcard declarations cover only current read tools.
				if target, exists := registry.Describe(use.App); exists && target.API != nil {
					for _, candidate := range target.API.Tools {
						if candidate.SideEffects == "read" {
							tools = append(tools, candidate.Name)
						}
					}
				}
			}
			for _, tool := range tools {
				if use.App == name {
					continue
				}
				item := PermissionBundleItem{Caller: name, Principal: principal, App: use.App, Tool: tool, Why: use.Why}
				capability, exists := registry.Capability(use.App, tool)
				if !exists {
					addBlocked(item, "unavailable_capability")
					continue
				}
				item.Title, item.SideEffects = capability.Tool.Title, capability.Tool.SideEffects
				if destructivePolicyBlocked(principal, capability.Tool) {
					addBlocked(item, "destructive_policy")
					continue
				}
				if mode == "declared" && !caller.Signed {
					addBlocked(item, "unsigned_caller")
					continue
				}
				if use.App == "providers" && tool == "infer" {
					addBlocked(item, "runtime_scope_required")
					continue
				}
				if (mode == "grants" || capability.Tool.RequireGrant) && grantUndecided(use.App, tool) {
					item.Kind = "grant"
					add(item)
				}
				if mode == "declared" && item.SideEffects != "read" {
					if _, decided := b.consents.consents[recordKey(scoped, use.App, tool)]; !decided {
						item.Kind = "consent"
						add(item)
					}
				}
			}
		}
	}
	for key, entry := range b.grantRequests {
		if entry.Principal != principal || !current[key] || grantRequestDecided(entry, decisions) || entry.Tool == "*" {
			continue
		}
		item := PermissionBundleItem{Kind: "grant", Caller: name, Principal: principal, App: entry.App, Tool: entry.Tool, Title: entry.Title, SideEffects: entry.SideEffects, RequestID: entry.RequestID, Details: cloneGrantRequest(entry.GrantRequest).Details}
		target := entry.App
		if strings.HasPrefix(target, "providers:") {
			target = "providers"
		}
		targets[target] = true
		if item.SideEffects == "destructive" {
			capability, exists := registry.Capability(target, entry.Tool)
			if !exists || destructivePolicyBlocked(principal, capability.Tool) {
				addBlocked(item, "destructive_policy")
				continue
			}
		}
		if mode == "declared" && (!caller.Signed || !registry.AllowedByDeclaration(name, target, entry.Tool)) {
			addBlocked(item, "undeclared_capability")
			continue
		}
		add(item)
	}
	for _, item := range items {
		bundle.Items = append(bundle.Items, item)
	}
	for _, item := range blocked {
		bundle.Blocked = append(bundle.Blocked, item)
	}
	sort.Slice(bundle.Items, func(i, j int) bool { return bundleItemKey(bundle.Items[i]) < bundleItemKey(bundle.Items[j]) })
	sort.Slice(bundle.Blocked, func(i, j int) bool { return bundleItemKey(bundle.Blocked[i]) < bundleItemKey(bundle.Blocked[j]) })
	if !withRevision {
		return bundle, true
	}
	// Include active package receipts, epochs, complete capability contracts and
	// all decisions for this principal, not only visible pending row labels.
	type identity struct {
		App     App
		Scope   string
		Receipt string
		Epoch   uint64
	}
	identities := map[string]identity{}
	for target := range targets {
		app, _ := registry.Describe(target)
		receipt := ""
		if identityView.Identity != nil {
			receipt = identityView.Identity(target)
		}
		b.rotationMu.RLock()
		epoch := b.identityEpoch[target]
		b.rotationMu.RUnlock()
		identities[target] = identity{app, scope(target), receipt, epoch}
	}
	grants := []Grant{}
	consents := []Consent{}
	for _, g := range decisions {
		if g.Principal == principal {
			grants = append(grants, g)
		}
	}
	for _, c := range sortedRecords(b.consents.consents) {
		if c.Caller == scoped {
			consents = append(consents, c)
		}
	}
	raw, _ := json.Marshal(struct {
		Bundle   PermissionBundle
		Identity map[string]identity
		Grants   []Grant
		Consents []Consent
	}{bundle, identities, grants, consents})
	hash := sha256.Sum256(raw)
	bundle.Revision = hex.EncodeToString(hash[:])
	return bundle, true
}

// DecidePermissionBundle never accepts client-selected tuples. The revision
// commits exactly the currently reviewed request, including newly declared
// permissions. It grants no wildcard and never approves an operation plan.
func (b *Bus) DecidePermissionBundle(app, revision string, allow bool) (BundleDecision, error) {
	var receipt BundleDecision
	if !appNameRE.MatchString(app) || len(revision) != 64 {
		return receipt, ErrPermissionBundleChanged
	}
	if b.permissions == nil {
		return receipt, fmt.Errorf("atomic permission persistence is not configured")
	}
	err := b.permissionView(func(registry *Registry, current map[string]bool, identity PermissionIdentityView) error {
		for _, previous := range b.BundleDecisions() {
			if previous.App == app && previous.Revision == revision {
				if previous.Allow != allow {
					return ErrPermissionBundleChanged
				}
				receipt = previous
				return nil // historical acknowledgement, never reapply
			}
		}
		bundle, ok := b.permissionBundleLocked(registry, current, identity, app, true)
		if !ok || bundle.Revision != revision || len(bundle.Items) == 0 {
			return ErrPermissionBundleChanged
		}
		grants, consents := maps.Clone(b.grants.grants), maps.Clone(b.consents.consents)
		now := time.Now().UTC()
		for _, item := range bundle.Items {
			if item.Tool == "*" {
				return ErrPermissionBundleChanged
			}
			if item.SideEffects == "destructive" {
				capability, exists := registry.Capability(item.App, item.Tool)
				if !exists || destructivePolicyBlocked(item.Principal, capability.Tool) {
					return ErrPermissionBundleChanged
				}
			}
			switch item.Kind {
			case "grant":
				setGrantDecision(grants, item.Principal, item.App, item.Tool, allow, now)
			case "consent":
				scoped := strings.TrimPrefix(item.Principal, "app:")
				key := recordKey(scoped, item.App, item.Tool)
				consents[key] = Consent{Caller: scoped, App: item.App, Tool: item.Tool, Allowed: allow, UpdatedAt: now}
			default:
				return ErrPermissionBundleChanged
			}
		}
		receipt = BundleDecision{App: app, Revision: revision, Allow: allow, DecidedAt: now, Count: len(bundle.Items)}
		if err := b.permissions.save(grants, consents, &receipt); err != nil {
			return err
		}
		b.grants.grants, b.consents.consents = grants, consents
		for _, item := range bundle.Items {
			if item.Kind == "grant" {
				b.clearGrantRequestsLocked(item.Principal, item.App, item.Tool)
			}
		}
		return nil
	})
	if err == nil {
		b.permissionsChanged()
	}
	return receipt, err
}
