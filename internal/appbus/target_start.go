// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"context"
	"reflect"
)

type callGuard func() *CallError
type callGuardsContextKey struct{}

func withCallGuard(ctx context.Context, guard callGuard) context.Context {
	parents, _ := ctx.Value(callGuardsContextKey{}).([]callGuard)
	guards := append(append([]callGuard(nil), parents...), guard)
	return context.WithValue(ctx, callGuardsContextKey{}, guards)
}

// The caller holds the identity read gate; guards never acquire lifecycle
// locks or start modules. Skills carry these checks instead of retaining the
// global read lock across nested calls which may need a host lifecycle lock.
func validateCallGuards(ctx context.Context, own callGuard) *CallError {
	parents, _ := ctx.Value(callGuardsContextKey{}).([]callGuard)
	for _, guard := range parents {
		if denied := guard(); denied != nil {
			return denied
		}
	}
	if own != nil {
		return own()
	}
	return nil
}

func undispatchedContextError(ctx context.Context) *CallError {
	if ctx.Err() == context.DeadlineExceeded {
		return &CallError{Code: "repeat", Message: "call deadline elapsed before the API request was dispatched", Hint: "wait for module startup, then repeat the same request with the same dedup_key; no handler was invoked", Retryable: true}
	}
	if ctx.Err() != nil {
		return errorOnly("cancelled", "call cancelled before handler dispatch", "", "start a new call when needed")
	}
	return nil
}

func (b *Bus) callAuthorizationGuard(identity appIdentitySnapshot, principal, target string, view CapabilityView, meta CallMeta) callGuard {
	return func() *CallError {
		if !b.identitySnapshotCurrent(identity) {
			return errorOnly("identity_changed", "caller or target identity changed before dispatch", "", "request a fresh authorization")
		}
		current, found := b.registry.Capability(target, view.Tool.Name)
		if !found || current.Kind != view.Kind || !reflect.DeepEqual(current.Tool, view.Tool) || !reflect.DeepEqual(current.Skill, view.Skill) {
			return errorOnly("identity_changed", "capability contract changed before dispatch", "", "refresh apps.describe and request a fresh authorization")
		}
		return b.authorize(principal, target, current.Tool, meta)
	}
}
