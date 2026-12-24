// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/dexus/dockerclient"
	"github.com/quardexus/multidex/internal/securematerial"

	"github.com/quardexus/multidex/internal/atomicfs"
)

func (m *Manager) run(ctx context.Context, rec operationRecord) {
	defer m.wg.Done()
	defer func() {
		m.mu.Lock()
		if cancel := m.active[rec.View.ID]; cancel != nil {
			cancel()
		}
		delete(m.active, rec.View.ID)
		m.mu.Unlock()
	}()
	ctx, release, err := m.prepareBootstrap(ctx, rec)
	finish := func(result *Environment, runErr error, committed bool) {
		if cleanupErr := release(); cleanupErr != nil {
			runErr = &Failure{Code: "outcome_unknown", Message: "Bootstrap lease cleanup could not be confirmed: " + cleanupErr.Error()}
		}
		m.finish(rec.View.ID, result, runErr, committed)
	}
	if err != nil {
		finish(nil, err, false)
		return
	}
	select {
	case m.workers <- struct{}{}:
		defer func() { <-m.workers }()
	case <-ctx.Done():
		finish(nil, ctx.Err(), false)
		return
	}
	if err := m.progress(rec.View.ID, "probing", nil); err != nil {
		finish(nil, err, false)
		return
	}
	result, committed, err := m.execute(ctx, rec)
	finish(result, err, committed)
}

func (m *Manager) progress(id, phase string, progress *Progress) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.readOperationLocked(id)
	if err != nil {
		return err
	}
	if rec.View.State == "cancelling" {
		return context.Canceled
	}
	switch rec.View.State {
	case "completed", "failed", "cancelled", "unknown":
		return &Failure{Code: "operation_finished", Message: "A terminal environment operation cannot accept late progress."}
	}
	rec.View.State = "running"
	rec.View.Phase = phase
	rec.View.Progress = progress
	rec.View.UpdatedAt = time.Now().UTC()
	return m.writeOperationLocked(rec)
}

func (m *Manager) finish(id string, result *Environment, err error, committed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, readErr := m.readOperationLocked(id)
	if readErr != nil {
		return
	}
	rec.View.Cancellable = false
	rec.View.UpdatedAt = time.Now().UTC()
	rec.View.Result = result
	if committed {
		rec.View.SideEffect = "committed"
	}
	switch {
	case err == nil:
		rec.View.State = "completed"
		rec.View.Phase = "completed"
	case committed || unknownOutcome(err):
		rec.View.State = "unknown"
		rec.View.SideEffect = "unknown"
		rec.View.Error = &Failure{Code: "outcome_unknown", Message: err.Error()}
	case errors.Is(err, context.Canceled):
		rec.View.State = "cancelled"
		rec.View.Error = &Failure{Code: "cancelled", Message: "Environment operation was cancelled before activation."}
	default:
		rec.View.State = "failed"
		var failure *Failure
		if errors.As(err, &failure) {
			rec.View.Error = failure
		} else {
			rec.View.Error = &Failure{Code: "environment_failed", Message: err.Error()}
		}
	}
	// If storage fails here, the durable old record remains nonterminal; after
	// restart it is explicitly unknown, never a fabricated successful retry.
	_ = m.writeOperationLocked(rec)
}

func unknownOutcome(err error) bool {
	var failure *Failure
	return errors.As(err, &failure) && (failure.Code == "outcome_unknown" || failure.Code == "acquisition_outcome_unknown")
}

func (m *Manager) commitLocked(ctx context.Context, rec operationRecord, next state) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := m.readOperationLocked(rec.View.ID)
	if err != nil {
		return err
	}
	if current.View.State == "cancelling" {
		return context.Canceled
	}
	current.View.Phase = "activating"
	current.View.Cancellable = false
	current.View.UpdatedAt = time.Now().UTC()
	if err = m.writeOperationLocked(current); err != nil {
		return err
	}
	return m.saveStateLocked(next)
}

func (m *Manager) execute(ctx context.Context, rec operationRecord) (*Environment, bool, error) {
	r := rec.Request
	if r.Action == "probe" && r.ProviderID == "multidex.docker" {
		return m.executeDockerProbe(ctx, rec)
	}
	switch r.Action {
	case "import_provider":
		return m.importProviderPackage(ctx, rec)
	case "probe":
		m.mu.Lock()
		providers := m.providersLocked()
		if r.ProviderID != "" {
			p, err := m.providerLocked(r.ProviderID)
			if err != nil {
				m.mu.Unlock()
				return nil, false, err
			}
			providers = []Provider{p}
		}
		m.mu.Unlock()
		found, dockerSnapshot, err := m.discoverHost(ctx, providers, r.ProviderID)
		if err != nil {
			return nil, false, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		next := cloneState(m.state)
		applyProbeResults(&next, r.ProviderID, found, dockerSnapshot)
		err = m.commitLocked(ctx, rec, next)
		return nil, err == nil, err
	case "attach", "prepare":
		m.mu.Lock()
		p, err := m.providerVersionLocked(r.ProviderID, r.ProviderVersion)
		m.mu.Unlock()
		if err != nil {
			return nil, false, err
		}
		if r.ProfileID != "" {
			found := false
			for _, profile := range p.Profiles {
				found = found || profile.ID == r.ProfileID
			}
			if !found {
				return nil, false, &Failure{Code: "unknown_profile", Message: "The requested preparation profile is not owned by this provider."}
			}
		}
		if r.Action == "prepare" && r.EnvironmentID != "" {
			return m.prepareComposite(ctx, rec, p)
		}
		var environment Environment
		if r.Action == "attach" {
			environment, err = m.options.Probe(ctx, p, r.Executable, m.options.Host)
		} else {
			if m.options.Acquirer == nil {
				return nil, false, &Failure{Code: "preparation_unavailable", Message: "Automatic preparation is not available for this provider."}
			}
			if action := m.options.Acquirer.Availability(p, m.options.Host); !action.Allowed {
				return nil, false, &Failure{Code: action.ReasonCode, Message: action.Message}
			}
			progress := func(phase string, value Progress) { _ = m.progress(rec.View.ID, phase, &value) }
			if acquirer, ok := m.options.Acquirer.(ProfileAcquirer); ok {
				environment, err = acquirer.AcquireProfile(ctx, p, r.Version, r.ProfileID, filepath.Join(m.root, "environments"), progress)
			} else {
				environment, err = m.options.Acquirer.Acquire(ctx, p, r.Version, filepath.Join(m.root, "environments"), progress)
			}
			if err == nil {
				rel, relErr := filepath.Rel(filepath.Join(m.root, "environments"), environment.Executable)
				if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) || environment.Source != "managed" {
					return nil, false, &Failure{Code: "invalid_acquisition", Message: "Acquired environment is outside managed storage."}
				}
			}
		}
		if err != nil {
			return nil, false, err
		}
		if environment.ProviderID != p.ID || environment.Status != "ready" || environment.Target != m.options.Host.ID() || !sha256Pattern.MatchString(environment.SHA256) {
			return nil, false, &Failure{Code: "invalid_environment", Message: "The runtime resolver returned an invalid environment."}
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		next := cloneState(m.state)
		if prior, ok := next.Environments[environment.ID]; ok {
			environment.InstalledAt = prior.InstalledAt
			environment.Source = prior.Source
		}
		next.Environments[environment.ID] = environment
		if next.Preferences.Defaults[p.ID] == "" {
			next.Preferences.Defaults[p.ID] = environment.ID
		}
		if r.Action == "prepare" {
			err = m.commitPreparedLocked(rec, next)
		} else {
			err = m.commitLocked(ctx, rec, next)
		}
		return &environment, err == nil, err
	case "register_provider", "update_provider":
		if r.Provider == nil || r.Provider.Builtin {
			return nil, false, &Failure{Code: "invalid_provider", Message: "A custom provider descriptor is required."}
		}
		p := *r.Provider
		m.mu.Lock()
		registry := m.providersLocked()
		m.mu.Unlock()
		if err := ValidateProvider(p, registry); err != nil {
			return nil, false, err
		}
		if !filepath.IsAbs(p.Adapter.Executable) {
			return nil, false, &Failure{Code: "invalid_adapter", Message: "Select an absolute adapter executable path."}
		}
		digest, err := fileHash(ctx, p.Adapter.Executable)
		if err != nil || digest != p.Adapter.SHA256 {
			return nil, false, &Failure{Code: "adapter_integrity", Message: "The adapter executable does not match its declared SHA-256."}
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		next := cloneState(m.state)
		for key := range next.ProviderPackages {
			if strings.HasPrefix(key, p.ID+"@") && !providerDescriptorEqual(next.Providers[p.ID], p) {
				return nil, false, &Failure{Code: "provider_package_required", Message: "Update this provider with a signed package from its existing publisher."}
			}
		}
		if err = ValidateProvider(p, m.providersLocked()); err != nil {
			return nil, false, err
		}
		if err := activateProviderVersion(&next, p, r.Action, r.ExpectedVersion, m.providersLocked()...); err != nil {
			return nil, false, err
		}
		err = m.commitLocked(ctx, rec, next)
		return nil, err == nil, err
	case "remove":
		return m.remove(ctx, rec)
	}
	return nil, false, &Failure{Code: "unknown_action", Message: "Unknown environment action."}
}

func (m *Manager) remove(ctx context.Context, rec operationRecord) (*Environment, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	environment, ok := m.state.Environments[rec.Request.EnvironmentID]
	if !ok {
		return nil, false, &Failure{Code: "environment_unknown", Message: "The environment is not registered."}
	}
	for _, lease := range m.state.Leases {
		if lease.EnvironmentID == environment.ID {
			return nil, false, &Failure{Code: "environment_in_use", Message: "An application or build still uses this environment."}
		}
	}
	if len(compositeDependents(m.state.Environments, environment.ID)) != 0 {
		return nil, false, &Failure{Code: "environment_in_use", Message: "A prepared profile still references this base environment; remove its managed tools first."}
	}
	// Detaching a system environment only removes this host's reference. Its
	// files and any system/user package-manager registrations stay untouched.
	next := cloneState(m.state)
	delete(next.Environments, environment.ID)
	if next.Preferences.Defaults[environment.ProviderID] == environment.ID {
		delete(next.Preferences.Defaults, environment.ProviderID)
	}
	if environment.Source == "system" {
		err := m.commitLocked(ctx, rec, next)
		return nil, err == nil, err
	}
	// Managed acquisitions include an ownership receipt at their environment
	// root. Removal must never infer a root from an arbitrary executable path.
	var dir string
	var err error
	if environment.Source == "composite" {
		dir, err = compositeOwnedRoot(m.root, environment, m.state.Environments)
	} else {
		dir, err = managedRoot(m.root, environment)
	}
	if err != nil {
		return nil, false, err
	}
	if err = ctx.Err(); err != nil {
		return nil, false, err
	}
	retired := dir + ".retired-" + rec.View.ID
	if err = atomicfs.Rename(dir, retired); err != nil {
		return nil, false, err
	}
	if err = m.commitLocked(ctx, rec, next); err != nil {
		if unknownOutcome(err) {
			return nil, true, err
		}
		restoreErr := atomicfs.Rename(retired, dir)
		return nil, restoreErr != nil, errors.Join(err, restoreErr)
	}
	// Only the verified, renamed managed root is recursively removed. A failed
	// cleanup leaves a retired tree for a later sweep, not a live installation.
	if err = os.RemoveAll(retired); err != nil {
		return nil, true, fmt.Errorf("environment detached but retired files need cleanup: %w", err)
	}
	return nil, true, nil
}

type managedReceipt struct {
	Schema     string                    `json:"schema"`
	ProviderID string                    `json:"provider_id"`
	Version    string                    `json:"version"`
	Target     string                    `json:"target"`
	Executable string                    `json:"executable"`
	SHA256     string                    `json:"sha256"`
	Tools      map[string]ToolExecutable `json:"tools,omitempty"`
	NativeSDK  *NativeSDK                `json:"native_sdk,omitempty"`
}

func managedRoot(root string, e Environment) (string, error) {
	base := filepath.Join(root, "environments")
	dir := filepath.Dir(e.Executable)
	for dir != base {
		rel, err := filepath.Rel(base, dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			break
		}
		if raw, err := securematerial.ReadRecord(filepath.Join(dir, ".multidex-environment.json"), managedReceiptLimit); err == nil {
			var receipt managedReceipt
			if len(raw) > managedReceiptLimit || json.Unmarshal(raw, &receipt) != nil || receipt.Schema != Schema || receipt.ProviderID != e.ProviderID || receipt.Version != e.Version || receipt.Target != e.Target || receipt.SHA256 != e.SHA256 || filepath.Clean(filepath.Join(dir, receipt.Executable)) != filepath.Clean(e.Executable) {
				return "", &Failure{Code: "invalid_ownership", Message: "Managed environment ownership receipt differs."}
			}
			for current := dir; current != base; current = filepath.Dir(current) {
				info, err := os.Lstat(current)
				if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
					return "", &Failure{Code: "invalid_ownership", Message: "Managed storage contains an unexpected link."}
				}
			}
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", &Failure{Code: "invalid_ownership", Message: "No managed ownership receipt was found."}
}

func (m *Manager) SetDefaults(revision uint64, defaults map[string]string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if revision != m.state.Revision {
		return m.state.Revision, &Failure{Code: "revision_conflict", Message: "Environment preferences changed; reload before saving."}
	}
	next := cloneState(m.state)
	for provider, id := range defaults {
		e, ok := next.Environments[id]
		if !ok || e.ProviderID != provider || e.Status != "ready" {
			return m.state.Revision, &Failure{Code: "environment_unavailable", Message: "The selected environment is not ready for this provider."}
		}
		next.Preferences.Defaults[provider] = id
	}
	if err := m.saveStateLocked(next); err != nil {
		return m.state.Revision, err
	}
	return m.state.Revision, nil
}

func (m *Manager) Pin(owner, id, environmentID string) (Environment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner == "" || id == "" || len(owner) > 256 || len(id) > 256 {
		return Environment{}, &Failure{Code: "invalid_lease", Message: "A stable lease owner and ID are required."}
	}
	if prior, ok := m.state.Leases[id]; ok && (prior.Owner != owner || prior.EnvironmentID != environmentID) {
		return Environment{}, &Failure{Code: "lease_conflict", Message: "This lease belongs to another environment or operation."}
	}
	e, ok := m.state.Environments[environmentID]
	if !ok || e.Status != "ready" {
		return Environment{}, &Failure{Code: "environment_unavailable", Message: "The pinned environment is not ready."}
	}
	next := cloneState(m.state)
	next.Leases[id] = Lease{ID: id, Owner: owner, EnvironmentID: environmentID}
	if err := m.saveStateLocked(next); err != nil {
		return Environment{}, err
	}
	return cloneEnvironment(next.Environments[environmentID]), nil
}
func (m *Manager) Release(owner, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease, ok := m.state.Leases[id]
	if !ok {
		return nil
	}
	if lease.Owner != owner {
		return &Failure{Code: "lease_conflict", Message: "This environment lease belongs to another owner."}
	}
	next := cloneState(m.state)
	delete(next.Leases, id)
	return m.saveStateLocked(next)
}

func (m *Manager) discoverHost(ctx context.Context, providers []Provider, providerID string) ([]Environment, *dockerclient.Environment, error) {
	found := []Environment{}
	dockerSnapshot := cloneDocker(nil)
	if providerID == "" {
		value, probeErr := m.options.DockerProbe(ctx, "")
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if probeErr != nil {
			value.Status = "unavailable"
			if value.ReasonCode == "" {
				value.ReasonCode = "docker_probe_failed"
			}
			value.Message = probeErr.Error()
		}
		dockerSnapshot = &value
	}
	for _, p := range providers {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if providerID != "" && p.ID != providerID {
			continue
		}
		seen := map[string]bool{}
		for _, candidate := range m.options.Candidates(p) {
			e, err := m.options.Probe(ctx, p, candidate, m.options.Host)
			if err == nil {
				found = append(found, e)
				seen[e.Executable] = true
			}
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
		}
		// What the user connected by hand is in no standard folder, and a busy
		// computer may have failed the version query of a runtime that is there.
		for executable, recorded := range m.recordedSystem(p.ID) {
			if seen[executable] {
				continue
			}
			e, err := m.options.Probe(ctx, p, executable, m.options.Host)
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if err == nil {
				found = append(found, e)
				continue
			}
			for _, prior := range recorded {
				if digest, hashErr := fileHash(ctx, executable); prior.Status == "ready" && hashErr == nil && digest == prior.SHA256 {
					found = append(found, prior)
				}
			}
		}
	}
	return found, dockerSnapshot, nil
}

// recordedSystem lists the environments of this computer known from earlier
// scans, by their executable.
func (m *Manager) recordedSystem(providerID string) map[string][]Environment {
	m.mu.Lock()
	defer m.mu.Unlock()
	recorded := map[string][]Environment{}
	for _, e := range m.state.Environments {
		if e.Source == "system" && e.ProviderID == providerID && e.Executable != "" {
			recorded[e.Executable] = append(recorded[e.Executable], cloneEnvironment(e))
		}
	}
	return recorded
}

func applyProbeResults(next *state, providerID string, found []Environment, dockerSnapshot *dockerclient.Environment) {
	if providerID == "" {
		next.Docker = dockerSnapshot
	}
	for id, e := range next.Environments {
		if e.Source == "system" && (providerID == "" || e.ProviderID == providerID) {
			e.Status = "unavailable"
			e.ReasonCode = "executable_unavailable"
			e.Message = "The recorded executable was not found with the same digest during discovery."
			next.Environments[id] = e
		}
	}
	for _, e := range found {
		if prior, ok := next.Environments[e.ID]; ok {
			e.InstalledAt = prior.InstalledAt
			e.Source = prior.Source
		}
		next.Environments[e.ID] = e
	}
	refreshCompositeStatus(next.Environments)
}

func probeStateChanged(prev, next state) bool {
	if (prev.Docker == nil) != (next.Docker == nil) {
		return true
	}
	if prev.Docker != nil && next.Docker != nil {
		a, errA := json.Marshal(prev.Docker)
		b, errB := json.Marshal(next.Docker)
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			return true
		}
	}
	if len(prev.Environments) != len(next.Environments) {
		return true
	}
	a, errA := json.Marshal(prev.Environments)
	b, errB := json.Marshal(next.Environments)
	return errA != nil || errB != nil || !bytes.Equal(a, b)
}

// ProbeBackground runs a silent, coalesced host discovery pass without adding
// completed entries to the durable operations journal. Close cancels and waits
// for any in-flight background probe before returning.
func (m *Manager) ProbeBackground() {
	m.mu.Lock()
	if m.closed || m.bgProbing {
		m.mu.Unlock()
		return
	}
	m.bgProbing = true
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			m.bgProbing = false
			m.mu.Unlock()
		}()
		select {
		case m.workers <- struct{}{}:
			defer func() { <-m.workers }()
		case <-m.ctx.Done():
			return
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return
		}
		providers := m.providersLocked()
		m.mu.Unlock()
		found, dockerSnapshot, err := m.discoverHost(m.ctx, providers, "")
		if err != nil || m.ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.closed {
			return
		}
		next := cloneState(m.state)
		applyProbeResults(&next, "", found, dockerSnapshot)
		if probeStateChanged(m.state, next) {
			_ = m.saveStateLocked(next)
		}
	}()
}
