// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"path/filepath"
	"sort"
)

// Resolve returns a currently verified executable, never a PATH guess. Version
// is exact when provided; the caller must not substitute a nearby version for
// a package lock. Preparing a missing runtime is a separate journaled action.
func (m *Manager) Resolve(ctx context.Context, providerID, version string) (Environment, error) {
	m.mu.Lock()
	_, err := m.providerLocked(providerID)
	if err != nil {
		m.mu.Unlock()
		return Environment{}, err
	}
	preferred := m.state.Preferences.Defaults[providerID]
	candidates := []Environment{}
	for _, e := range m.state.Environments {
		if e.ProviderID == providerID && e.Status == "ready" && e.Target == m.options.Host.ID() && (version == "" || e.Version == version) {
			candidates = append(candidates, cloneEnvironment(e))
		}
	}
	m.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool {
		if (candidates[i].ID == preferred) != (candidates[j].ID == preferred) {
			return candidates[i].ID == preferred
		}
		return candidates[i].ID < candidates[j].ID
	})
	var lastErr error
	for _, e := range candidates {
		if err := verifyEnvironment(ctx, e); err == nil {
			return e, nil
		} else {
			lastErr = err
		}
		if ctx.Err() != nil {
			return Environment{}, ctx.Err()
		}
	}
	if lastErr != nil {
		return Environment{}, lastErr
	}
	return Environment{}, &Failure{Code: "runtime_missing", Message: "No ready environment matches " + providerID + " at the requested version. Prepare or attach that version first."}
}

func (m *Manager) ResolveByID(ctx context.Context, id string) (Environment, error) {
	m.mu.Lock()
	e, ok := m.state.Environments[id]
	e = cloneEnvironment(e)
	m.mu.Unlock()
	if !ok || e.Status != "ready" || e.Target != m.options.Host.ID() {
		return Environment{}, &Failure{Code: "environment_unavailable", Message: "The selected environment is not ready on this host."}
	}
	if err := verifyEnvironment(ctx, e); err != nil {
		return Environment{}, err
	}
	return e, nil
}

func verifyEnvironment(ctx context.Context, e Environment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.Source == "composite" {
		if _, err := readCompositeReceipt(e); err != nil {
			return err
		}
	}
	if needsNativeSDK(e.ProviderID, e.Target) || e.NativeSDK != nil {
		if err := VerifyNativeSDK(ctx, e.NativeSDK, e.Target); err != nil {
			return err
		}
	}
	resolved, err := canonicalExistingPath(e.Executable)
	if err != nil || filepath.Clean(resolved) != filepath.Clean(e.Executable) {
		return &Failure{Code: "environment_changed", Message: "The registered executable path changed. Probe and select the environment again."}
	}
	digest, err := fileHash(ctx, e.Executable)
	if err != nil {
		return err
	}
	if digest != e.SHA256 {
		return &Failure{Code: "environment_changed", Message: "The registered executable has changed since it was selected. Probe and select the environment again."}
	}
	for _, name := range requiredCompanions(e.ProviderID) {
		if _, exists := e.Tools[name]; !exists {
			return &Failure{Code: "incomplete_toolchain", Message: "The registered environment lacks verified " + name + "; probe or attach the complete toolchain again."}
		}
	}
	for name, tool := range e.Tools {
		resolved, err := canonicalExistingPath(tool.Path)
		if err != nil || filepath.Clean(resolved) != filepath.Clean(tool.Path) {
			return &Failure{Code: "environment_changed", Message: "The registered companion tool path changed: " + name}
		}
		digest, err := fileHash(ctx, tool.Path)
		if err != nil || digest != tool.SHA256 {
			return &Failure{Code: "environment_changed", Message: "The registered companion tool changed: " + name + ". Probe and select the complete environment again."}
		}
	}
	return nil
}

// Provider returns a detached descriptor so API callers cannot mutate the
// manager's registered adapter or capabilities through shared slice storage.
func (m *Manager) Provider(id string) (Provider, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.providerLocked(id)
	if err != nil {
		return Provider{}, err
	}
	copy := cloneState(state{Providers: map[string]Provider{id: p}})
	return copy.Providers[id], nil
}
