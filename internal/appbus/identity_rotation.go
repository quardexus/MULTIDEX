// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

type appIdentitySnapshot struct {
	caller      string
	target      string
	callerEpoch uint64
	targetEpoch uint64
}

type identityReadGateContextKey struct{}

// AppIdentityRotation is a prepared, durable removal of every authorization
// decision in which app is either caller or target. The three store locks and
// identityGate remain held until Commit or Rollback, so a UI decision cannot
// race into the gap between publisher admission and executable activation.
//
// A crash after preparation is deliberately fail-closed: some or all old
// decisions may already be absent, but the replacement can never inherit an
// allow decision that was acknowledged as removed.
type AppIdentityRotation struct {
	bus *Bus
	app string

	previousGrants   map[string]Grant
	previousConsents map[string]Consent
	previousSeeds    map[string]Seed

	mu   sync.Mutex
	done bool
}

// PrepareAppIdentityRotation durably removes both inbound and outbound
// authority for app. Commit additionally invalidates alias-keyed in-memory
// state; Rollback restores the durable snapshots when activation fails.
func (b *Bus) PrepareAppIdentityRotation(app string) (*AppIdentityRotation, error) {
	app = strings.TrimSpace(app)
	if !appNameRE.MatchString(app) {
		return nil, fmt.Errorf("invalid app identity %q", app)
	}

	b.identityGate.Lock()
	if !b.beginIdentityRotation(app) {
		b.identityGate.Unlock()
		return nil, fmt.Errorf("app identity %q is already being replaced", app)
	}

	// Fixed lock order is part of the transaction contract. All ordinary
	// store access takes at most one of these locks.
	b.grants.mu.Lock()
	b.consents.mu.Lock()
	b.seeds.mu.Lock()

	previousGrants := cloneGrants(b.grants.grants)
	previousConsents := cloneConsents(b.consents.consents)
	previousSeeds := cloneSeeds(b.seeds.entries)
	nextGrants := grantsWithoutApp(previousGrants, app)
	nextConsents := consentsWithoutApp(previousConsents, app)
	nextSeeds := seedsWithoutApp(previousSeeds, app)

	grantSaved := false
	consentSaved := false
	seedSaved := false
	if err := b.grants.saveSnapshot(nextGrants); err != nil {
		b.abortIdentityPreparation(app)
		return nil, fmt.Errorf("remove app grants: %w", err)
	}
	grantSaved = true
	if err := b.consents.save(nextConsents); err != nil {
		return nil, b.failIdentityPreparation(app, err, grantSaved, consentSaved, seedSaved,
			previousGrants, nextGrants, previousConsents, nextConsents, previousSeeds, nextSeeds)
	}
	consentSaved = true
	if err := b.seeds.save(nextSeeds); err != nil {
		return nil, b.failIdentityPreparation(app, err, grantSaved, consentSaved, seedSaved,
			previousGrants, nextGrants, previousConsents, nextConsents, previousSeeds, nextSeeds)
	}
	seedSaved = true
	_ = seedSaved

	b.grants.grants = nextGrants
	b.consents.consents = nextConsents
	b.seeds.entries = nextSeeds
	return &AppIdentityRotation{
		bus: b, app: app,
		previousGrants: previousGrants, previousConsents: previousConsents, previousSeeds: previousSeeds,
	}, nil
}

func (b *Bus) failIdentityPreparation(app string, cause error, grantSaved, consentSaved, seedSaved bool,
	previousGrants, nextGrants map[string]Grant,
	previousConsents, nextConsents map[string]Consent,
	previousSeeds, nextSeeds map[string]Seed,
) error {
	errs := []error{cause}
	if seedSaved {
		if err := b.seeds.save(previousSeeds); err != nil {
			b.seeds.entries = nextSeeds
			errs = append(errs, fmt.Errorf("restore app seeds: %w", err))
		} else {
			b.seeds.entries = previousSeeds
		}
	}
	if consentSaved {
		if err := b.consents.save(previousConsents); err != nil {
			b.consents.consents = nextConsents
			errs = append(errs, fmt.Errorf("restore app consents: %w", err))
		} else {
			b.consents.consents = previousConsents
		}
	}
	if grantSaved {
		if err := b.grants.saveSnapshot(previousGrants); err != nil {
			b.grants.grants = nextGrants
			errs = append(errs, fmt.Errorf("restore app grants: %w", err))
		} else {
			b.grants.grants = previousGrants
		}
	}
	b.abortIdentityPreparation(app)
	return errors.Join(errs...)
}

func (b *Bus) abortIdentityPreparation(app string) {
	b.seeds.mu.Unlock()
	b.consents.mu.Unlock()
	b.grants.mu.Unlock()
	b.endIdentityRotation(app)
	b.identityGate.Unlock()
}

// Commit makes the durable removal final and clears every alias-keyed
// in-memory object that could otherwise be delivered to the replacement.
func (rotation *AppIdentityRotation) Commit() {
	if rotation == nil || rotation.bus == nil {
		return
	}
	rotation.mu.Lock()
	defer rotation.mu.Unlock()
	if rotation.done {
		return
	}
	rotation.bus.purgeAppIdentityState(rotation.app)
	rotation.done = true
	rotation.bus.abortIdentityPreparation(rotation.app)
}

// Rollback restores the previous durable decisions after a failed activation.
// If any restore write fails, that store remains in its filtered state: losing
// an allow is recoverable, while resurrecting one only in memory is unsafe.
func (rotation *AppIdentityRotation) Rollback() error {
	if rotation == nil || rotation.bus == nil {
		return nil
	}
	rotation.mu.Lock()
	defer rotation.mu.Unlock()
	if rotation.done {
		return nil
	}
	b := rotation.bus
	var errs []error
	if err := b.seeds.save(rotation.previousSeeds); err != nil {
		errs = append(errs, fmt.Errorf("restore app seeds: %w", err))
	} else {
		b.seeds.entries = rotation.previousSeeds
	}
	if err := b.consents.save(rotation.previousConsents); err != nil {
		errs = append(errs, fmt.Errorf("restore app consents: %w", err))
	} else {
		b.consents.consents = rotation.previousConsents
	}
	if err := b.grants.saveSnapshot(rotation.previousGrants); err != nil {
		errs = append(errs, fmt.Errorf("restore app grants: %w", err))
	} else {
		b.grants.grants = rotation.previousGrants
	}
	rotation.done = true
	b.abortIdentityPreparation(rotation.app)
	return errors.Join(errs...)
}

func (b *Bus) beginIdentityRotation(app string) bool {
	b.rotationMu.Lock()
	defer b.rotationMu.Unlock()
	if b.rotating[app] {
		return false
	}
	// Never decrement on rollback. Invalidating an admitted old-identity call
	// is safe; allowing it to resume after a failed replacement would recreate
	// the exact before/after race this generation is meant to close.
	b.identityEpoch[app]++
	b.rotating[app] = true
	return true
}

func (b *Bus) endIdentityRotation(app string) {
	b.rotationMu.Lock()
	delete(b.rotating, app)
	b.rotationMu.Unlock()
}

func (b *Bus) identityRotating(principal, target string) bool {
	b.rotationMu.RLock()
	defer b.rotationMu.RUnlock()
	if b.rotating[target] {
		return true
	}
	caller := strings.TrimPrefix(principal, "app:")
	if caller == principal {
		return false
	}
	if cut := strings.IndexByte(caller, '@'); cut >= 0 {
		caller = caller[:cut]
	}
	return b.rotating[caller]
}

func (b *Bus) captureIdentitySnapshot(principal, target string) (appIdentitySnapshot, bool) {
	caller := appAliasFromPrincipal(principal)
	b.rotationMu.RLock()
	defer b.rotationMu.RUnlock()
	snapshot := appIdentitySnapshot{
		caller: caller, target: target,
		callerEpoch: b.identityEpoch[caller], targetEpoch: b.identityEpoch[target],
	}
	if caller != "" && b.rotating[caller] || target != "" && b.rotating[target] {
		return snapshot, false
	}
	return snapshot, true
}

func (b *Bus) identitySnapshotCurrent(snapshot appIdentitySnapshot) bool {
	b.rotationMu.RLock()
	defer b.rotationMu.RUnlock()
	if snapshot.caller != "" && (b.rotating[snapshot.caller] || b.identityEpoch[snapshot.caller] != snapshot.callerEpoch) {
		return false
	}
	if snapshot.target != "" && (b.rotating[snapshot.target] || b.identityEpoch[snapshot.target] != snapshot.targetEpoch) {
		return false
	}
	return true
}

func appAliasFromPrincipal(principal string) string {
	if !strings.HasPrefix(principal, "app:") {
		return ""
	}
	caller := strings.TrimPrefix(principal, "app:")
	if cut := strings.IndexByte(caller, '@'); cut >= 0 {
		caller = caller[:cut]
	}
	if !appNameRE.MatchString(caller) {
		return ""
	}
	return caller
}

// holdIdentityRead returns a context marker so recursive skill component
// calls share the outer read lock instead of recursively acquiring RWMutex
// while a writer is pending.
func (b *Bus) holdIdentityRead(ctx context.Context) (context.Context, func()) {
	if ctx != nil && ctx.Value(identityReadGateContextKey{}) != nil {
		return ctx, func() {}
	}
	b.identityGate.RLock()
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, identityReadGateContextKey{}, true), b.identityGate.RUnlock
}

// AcquireAppIdentityLease pins the caller/target generation through an
// external transport's request-write boundary. The caller must release it as
// soon as the request has been written (not after a streaming response), so a
// publisher rotation cannot slip between the final grant check and dispatch.
func (b *Bus) AcquireAppIdentityLease(caller, target string) (func(), error) {
	principal := "app:" + caller
	snapshot, ok := b.captureIdentitySnapshot(principal, target)
	if !ok || snapshot.caller == "" {
		return nil, fmt.Errorf("caller or target identity is being replaced")
	}
	b.identityGate.RLock()
	if !b.identitySnapshotCurrent(snapshot) {
		b.identityGate.RUnlock()
		return nil, fmt.Errorf("caller or target identity changed before dispatch")
	}
	return b.identityGate.RUnlock, nil
}

func grantsWithoutApp(source map[string]Grant, app string) map[string]Grant {
	next := cloneGrants(source)
	for key, grant := range next {
		if grant.App == app || principalReferencesApp(grant.Principal, app) {
			delete(next, key)
		}
	}
	return next
}

func consentsWithoutApp(source map[string]Consent, app string) map[string]Consent {
	next := cloneConsents(source)
	for key, entry := range next {
		if entry.App == app || callerReferencesApp(entry.Caller, app) {
			delete(next, key)
		}
	}
	return next
}

func seedsWithoutApp(source map[string]Seed, app string) map[string]Seed {
	next := cloneSeeds(source)
	for key, entry := range next {
		if entry.App == app || callerReferencesApp(entry.Caller, app) {
			delete(next, key)
		}
	}
	return next
}

func principalReferencesApp(principal, app string) bool {
	if !strings.HasPrefix(principal, "app:") {
		return false
	}
	return callerReferencesApp(strings.TrimPrefix(principal, "app:"), app)
}

func callerReferencesApp(caller, app string) bool {
	return caller == app || strings.HasPrefix(caller, app+"@")
}

func (b *Bus) purgeAppIdentityState(app string) {
	b.inbox.removeAppIdentity(app)
	b.registry.ClearFrameReady(app)
	b.events.removeAppIdentity(app)

	b.planMu.Lock()
	for id, plan := range b.plans {
		if plan.App == app || principalReferencesApp(plan.Principal, app) {
			delete(b.plans, id)
		}
	}
	b.planMu.Unlock()

	b.idemMu.Lock()
	for key := range b.idem {
		parts := strings.SplitN(key, "\x00", 5)
		if len(parts) >= 2 && (parts[1] == app || principalReferencesApp(parts[0], app)) {
			delete(b.idem, key)
		}
	}
	b.idemMu.Unlock()

	b.grantNoticeMu.Lock()
	for key := range b.grantNotices {
		parts := strings.SplitN(key, "\x00", 3)
		if len(parts) >= 2 && (parts[1] == app || principalReferencesApp(parts[0], app)) {
			delete(b.grantNotices, key)
		}
	}
	for key, entry := range b.grantRequests {
		if entry.App == app || principalReferencesApp(entry.Principal, app) {
			delete(b.grantRequests, key)
		}
	}
	b.grantNoticeMu.Unlock()

	b.targetSlots.Delete(app)
}

func (i *Inbox) removeAppIdentity(app string) {
	i.mu.Lock()
	responses := make([]chan CallResponse, 0)
	for target, items := range i.items {
		kept := items[:0]
		changed := false
		for _, item := range items {
			if target == app || principalReferencesApp(item.Envelope.From, app) {
				changed = true
				if pending, ok := i.pending[item.RequestID]; ok {
					delete(i.pending, item.RequestID)
					responses = append(responses, pending.ch)
				}
				continue
			}
			kept = append(kept, item)
		}
		if changed {
			if len(kept) == 0 {
				delete(i.items, target)
			} else {
				i.items[target] = kept
			}
			i.signalLocked(target)
		}
	}
	for requestID, pending := range i.pending {
		if pending.app == app || principalReferencesApp(pending.principal, app) {
			delete(i.pending, requestID)
			responses = append(responses, pending.ch)
		}
	}
	delete(i.items, app)
	delete(i.seq, app)
	i.signalLocked(app)
	i.mu.Unlock()

	response := failure("identity_changed", "target identity changed while the call was queued", "", "request a fresh authorization")
	for _, ch := range responses {
		ch <- response
		close(ch)
	}
}

func (h *EventHub) removeAppIdentity(app string) {
	h.mu.Lock()
	for subscription := range h.subs {
		subscription.mu.Lock()
		if subscription.app == app {
			subscription.closed = true
			subscription.queue = nil
			delete(h.subs, subscription)
		} else if len(subscription.queue) > 0 {
			kept := subscription.queue[:0]
			for _, event := range subscription.queue {
				if event.From != app {
					kept = append(kept, event)
				}
			}
			subscription.queue = kept
		}
		subscription.mu.Unlock()
	}
	h.mu.Unlock()
}
