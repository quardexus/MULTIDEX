// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/appcontract"
)

const grantRequestTTL = 10 * time.Minute
const maxGrantRequests = 256

// GrantRequest is an unfulfilled request, never an authorization. It survives
// browser reconnects for this process only; durable decisions remain in Grants.
type GrantRequest struct {
	RequestID     string                 `json:"request_id"`
	Principal     string                 `json:"principal"`
	App           string                 `json:"app"`
	Tool          string                 `json:"tool"`
	Title         string                 `json:"title"`
	SideEffects   string                 `json:"side_effects"`
	PolicyBlocked bool                   `json:"policy_blocked"`
	Reason        string                 `json:"reason,omitempty"`
	CreatedAt     time.Time              `json:"created_at"`
	ExpiresAt     time.Time              `json:"expires_at"`
	Details       map[string]interface{} `json:"details,omitempty"`
}

type pendingGrantRequest struct {
	GrantRequest
	identity            appIdentitySnapshot
	capability          string
	decisionFingerprint string
	current             func() bool
}

func capabilityFingerprint(value interface{}) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func cloneGrantRequest(value GrantRequest) GrantRequest {
	if value.Details != nil {
		raw, _ := json.Marshal(value.Details)
		value.Details = nil
		_ = json.Unmarshal(raw, &value.Details)
	}
	return value
}

func (b *Bus) grantRequestView(request GrantRequest) GrantRequest {
	view := cloneGrantRequest(request)
	tool := appcontract.Tool{Name: request.Tool, SideEffects: request.SideEffects}
	if capability, exists := b.registry.Capability(request.App, request.Tool); exists {
		tool = capability.Tool
	}
	view.SideEffects = tool.SideEffects
	view.PolicyBlocked = b.DestructivePolicyBlocked(request.Principal, tool)
	view.Reason = ""
	if view.PolicyBlocked {
		view.Reason = "destructive_policy"
	}
	return view
}

func (b *Bus) permissionsChanged() {
	if b.notify != nil {
		b.notify("bus_permissions_changed", map[string]interface{}{})
	}
}

// RecordGrantRequest is for trusted host callers. current rechecks an external
// scope (for example an exact provider fingerprint); it must be read-only.
func (b *Bus) RecordGrantRequest(request GrantRequest, current func() bool) {
	if request.Principal == "" || request.App == "" || request.Tool == "" {
		return
	}
	now := time.Now().UTC()
	decisions := b.grants.List()
	identity, ok := b.captureIdentitySnapshot(request.Principal, request.App)
	if !ok {
		return
	}
	entry := pendingGrantRequest{GrantRequest: cloneGrantRequest(request), identity: identity, current: current}
	entry.decisionFingerprint = grantDecisionFingerprint(entry, decisions)
	if current == nil {
		view, exists := b.registry.Capability(request.App, request.Tool)
		if !exists {
			return
		}
		entry.capability = capabilityFingerprint(view.Tool)
	}
	entry.RequestID = randomID("permission")
	entry.CreatedAt = now
	entry.ExpiresAt = now.Add(grantRequestTTL)
	key := recordKey(request.Principal, request.App, request.Tool)
	b.grantNoticeMu.Lock()
	if b.grantRequests == nil {
		b.grantRequests = make(map[string]pendingGrantRequest)
	}
	b.pruneGrantRequestsLocked(now)
	if !b.grantRequestCurrent(entry, now) || grantRequestDecided(entry, decisions) {
		b.grantNoticeMu.Unlock()
		return
	}
	previous, exists := b.grantRequests[key]
	if exists && grantRequestDecided(previous, decisions) {
		delete(b.grantRequests, key)
		exists = false
	}
	if exists {
		entry.RequestID, entry.CreatedAt, entry.ExpiresAt = previous.RequestID, previous.CreatedAt, previous.ExpiresAt
	}
	if !exists && len(b.grantRequests) >= maxGrantRequests {
		oldestKey := ""
		var oldest time.Time
		for itemKey, item := range b.grantRequests {
			if oldestKey == "" || item.CreatedAt.Before(oldest) {
				oldestKey, oldest = itemKey, item.CreatedAt
			}
		}
		delete(b.grantRequests, oldestKey)
		delete(b.grantNotices, oldestKey)
	}
	b.grantRequests[key] = entry
	last := b.grantNotices[key]
	publish := last.IsZero() || now.Sub(last) >= time.Minute
	if publish {
		b.grantNotices[key] = now
	}
	b.grantNoticeMu.Unlock()
	if b.notify != nil {
		// Every blocked attempt gets a fresh notice, even while its pending
		// request keeps the same identity. Replayed delivery can be deduplicated
		// without suppressing the user's next attempt after dismissing a popup.
		payload := cloneGrantRequest(entry.GrantRequest).Details
		if payload == nil {
			payload = map[string]interface{}{}
		}
		payload["request_id"], payload["principal"] = entry.RequestID, entry.Principal
		payload["notice_id"] = randomID("notice")
		payload["app"], payload["tool"] = entry.App, entry.Tool
		payload["title"], payload["side_effects"] = entry.Title, entry.SideEffects
		policy := b.grantRequestView(entry.GrantRequest)
		payload["policy_blocked"] = policy.PolicyBlocked
		if policy.Reason != "" {
			payload["reason"] = policy.Reason
		}
		payload["created_at"], payload["expires_at"] = entry.CreatedAt, entry.ExpiresAt
		b.notify("bus_grant_required", payload)
	}
	if publish || !exists {
		b.permissionsChanged()
	}
}

func (b *Bus) grantRequestCurrent(entry pendingGrantRequest, now time.Time) bool {
	if !now.Before(entry.ExpiresAt) || !b.identitySnapshotCurrent(entry.identity) {
		return false
	}
	if caller := appAliasFromPrincipal(entry.Principal); caller != "" {
		if b.GrantPrincipal(caller) != entry.Principal {
			return false
		}
		if _, exists := b.registry.Describe(caller); !exists {
			return false
		}
	}
	if entry.current != nil {
		return entry.current()
	}
	view, ok := b.registry.Capability(entry.App, entry.Tool)
	if !ok || entry.capability != capabilityFingerprint(view.Tool) {
		return false
	}
	if strings.HasPrefix(entry.Principal, "app:") && !view.Tool.RequireGrant && b.PolicyMode() != "grants" {
		return false
	}
	return true
}

func grantRequestDecided(entry pendingGrantRequest, decisions []Grant) bool {
	snapshot := make(map[string]Grant, len(decisions))
	for _, decision := range decisions {
		snapshot[recordKey(decision.Principal, decision.App, decision.Tool)] = decision
	}
	if grantAllowed(snapshot, entry.Principal, entry.App, entry.Tool) {
		return true
	}
	peerFamily := ""
	if strings.HasPrefix(entry.Principal, "peer:") {
		peerFamily = principalClass(entry.Principal)
		if grantAllowed(snapshot, peerFamily, entry.App, entry.Tool) {
			return true
		}
	}
	return entry.decisionFingerprint != grantDecisionFingerprint(entry, decisions)
}

func grantDecisionFingerprint(entry pendingGrantRequest, decisions []Grant) string {
	peerFamily := ""
	if strings.HasPrefix(entry.Principal, "peer:") {
		peerFamily = principalClass(entry.Principal)
	}
	relevant := make([]Grant, 0, 4)
	for _, decision := range decisions {
		if (decision.Principal == entry.Principal || peerFamily != "" && decision.Principal == peerFamily) && decision.App == entry.App &&
			(decision.Tool == entry.Tool || decision.Tool == "*") {
			relevant = append(relevant, decision)
		}
	}
	return capabilityFingerprint(relevant)
}

func (b *Bus) pruneGrantRequestsLocked(now time.Time) {
	for key, last := range b.grantNotices {
		if now.Sub(last) >= grantRequestTTL {
			delete(b.grantNotices, key)
		}
	}
	for key, entry := range b.grantRequests {
		if !b.grantRequestCurrent(entry, now) {
			delete(b.grantRequests, key)
		}
	}
}

func (b *Bus) GrantRequests() []GrantRequest {
	b.identityGate.RLock()
	defer b.identityGate.RUnlock()
	decisions := b.grants.List()
	b.grantNoticeMu.Lock()
	defer b.grantNoticeMu.Unlock()
	b.pruneGrantRequestsLocked(time.Now())
	out := make([]GrantRequest, 0, len(b.grantRequests))
	for key, entry := range b.grantRequests {
		if grantRequestDecided(entry, decisions) {
			delete(b.grantRequests, key)
			continue
		}
		out = append(out, b.grantRequestView(entry.GrantRequest))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].RequestID < out[j].RequestID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// DecideGrantRequest binds a trusted UI decision to a still-current issued
// request. No caller-supplied tuple can substitute another app or capability.
func (b *Bus) DecideGrantRequest(id, principal, app, tool string, allow bool) error {
	b.identityGate.RLock()
	defer b.identityGate.RUnlock()
	b.grantNoticeMu.Lock()
	key := recordKey(principal, app, tool)
	entry, ok := b.grantRequests[key]
	if !ok || id == "" || entry.RequestID != id || !b.grantRequestCurrent(entry, time.Now()) || grantRequestDecided(entry, b.grants.List()) {
		b.grantNoticeMu.Unlock()
		return fmt.Errorf("permission request no longer exists or its scope changed")
	}
	if err := b.grants.Set(principal, app, tool, allow); err != nil {
		b.grantNoticeMu.Unlock()
		return err
	}
	delete(b.grantRequests, key)
	b.grantNoticeMu.Unlock()
	b.permissionsChanged()
	return nil
}

func (b *Bus) clearGrantRequestsLocked(principal, app, tool string) {
	for key, entry := range b.grantRequests {
		if entry.Principal == principal && entry.App == app && (tool == "*" || entry.Tool == tool) {
			delete(b.grantRequests, key)
		}
	}
}

// PermissionModule is the module whose permissions button owns this request.
// Agent/peer requests belong to the target; app requests belong to the caller.
func PermissionModule(principal, target string) string {
	if caller := appAliasFromPrincipal(principal); caller != "" {
		return caller
	}
	if strings.HasPrefix(target, "providers:") {
		return "providers"
	}
	return target
}
