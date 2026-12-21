// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/quardexus/dexus/dockerclient"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/portableruntime"
	"github.com/quardexus/multidex/internal/securematerial"
)

const stateLimit = 16 << 20
const operationLimit = 1 << 20

type Request struct {
	RequestID       string    `json:"request_id"`
	Action          string    `json:"action"`
	ProviderID      string    `json:"provider_id,omitempty"`
	ProfileID       string    `json:"profile_id,omitempty"`
	ProviderVersion string    `json:"provider_version,omitempty"`
	ExpectedVersion string    `json:"expected_version,omitempty"`
	PackagePath     string    `json:"package_path,omitempty"`
	PackageSHA256   string    `json:"package_sha256,omitempty"`
	EnvironmentID   string    `json:"environment_id,omitempty"`
	Executable      string    `json:"executable,omitempty"`
	Version         string    `json:"version,omitempty"`
	Provider        *Provider `json:"provider,omitempty"`
	Origin          string    `json:"origin,omitempty"`
	Project         string    `json:"project,omitempty"`
}

// Acquirer returns an immutable, verified managed installation. Its caller
// owns activation, leases and the operation receipt; it never edits the system
// SDK, user's PATH or other environments.
type Acquirer interface {
	Availability(Provider, Target) AllowedAction
	Acquire(context.Context, Provider, string, string, func(string, Progress)) (Environment, error)
}

// ProfileAcquirer prepares optional tooling required by one exact profile.
// The base interface remains compatible with existing adapters.
type ProfileAcquirer interface {
	AcquireProfile(context.Context, Provider, string, string, string, func(string, Progress)) (Environment, error)
}

type Options struct {
	DockerProbe  func(context.Context, string) (dockerclient.Environment, error)
	DockerVerify func(context.Context, dockerclient.Environment) error
	Host         Target
	Acquirer     Acquirer
	// Managed enables the built-in guarded acquisition recipes. An injected
	// Acquirer takes precedence, so tests/offline hosts need no network.
	Managed    bool
	Probe      func(context.Context, Provider, string, Target) (Environment, error)
	Candidates func(Provider) []string
	// WriteState is a fault-injection seam for atomic-storage unit tests.
	// Production uses securematerial.AtomicWrite; journals keep their own write.
	WriteState func(string, []byte, int64) error
	// PackagePolicy uses the host's existing publisher trust registry. It is
	// consulted before any imported adapter is executed; signatures alone are
	// provenance, not permission to run code.
	PackagePolicy func(string) (installer.SigResult, error)
	CheckProvider func(context.Context, Provider, Target) error
	// AppCounts optionally reports the count of currently installed Multidex
	// apps per stack provider ID (e.g. "multidex.go", "multidex.web") for
	// host-verified display in build plan choice cards.
	AppCounts func() map[string]int
}
type state struct {
	Docker           *dockerclient.Environment  `json:"docker,omitempty"`
	Schema           string                     `json:"schema"`
	Revision         uint64                     `json:"revision"`
	Providers        map[string]Provider        `json:"providers"`
	ProviderVersions map[string]Provider        `json:"provider_versions,omitempty"`
	ProviderPackages map[string]ProviderPackage `json:"provider_packages,omitempty"`
	Environments     map[string]Environment     `json:"environments"`
	Preferences      Preferences                `json:"preferences"`
	Leases           map[string]Lease           `json:"leases"`
	SuccessfulBuilds map[string]successfulBuild `json:"successful_builds,omitempty"`
}
type Lease struct {
	ID            string `json:"id"`
	EnvironmentID string `json:"environment_id"`
	Owner         string `json:"owner"`
}
type operationRecord struct {
	Schema      string    `json:"schema"`
	Owner       string    `json:"owner"`
	Fingerprint string    `json:"fingerprint"`
	Request     Request   `json:"request"`
	View        Operation `json:"view"`
}

type Manager struct {
	mu               sync.Mutex
	root             string
	options          Options
	state            state
	active           map[string]context.CancelFunc
	bgProbing        bool
	ctx              context.Context
	cancel           context.CancelFunc
	closed           bool
	wg               sync.WaitGroup
	workers          chan struct{}
	approvedPackages map[string]installer.SigResult
}

func Open(root string, options Options) (*Manager, error) {
	if !filepath.IsAbs(root) || !ValidTarget(options.Host.ID()) {
		return nil, fmt.Errorf("absolute environment storage and a supported host target are required")
	}
	for _, dir := range []string{root, filepath.Join(root, "operations"), filepath.Join(root, "environments"), filepath.Join(root, "cache"), filepath.Join(root, "plans")} {
		if err := portableruntime.EnsureDirectory(dir, 0700); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{root: root, options: options, ctx: ctx, cancel: cancel, active: map[string]context.CancelFunc{}, workers: make(chan struct{}, 3)}
	if m.options.Probe == nil {
		m.options.Probe = ProbeExecutable
	}
	if m.options.Candidates == nil {
		m.options.Candidates = CandidateExecutables
	}
	if m.options.DockerProbe == nil {
		m.options.DockerProbe = discoverDocker
	}
	if m.options.DockerVerify == nil {
		m.options.DockerVerify = dockerclient.Verify
	}
	if m.options.WriteState == nil {
		m.options.WriteState = securematerial.AtomicWrite
	}
	if m.options.CheckProvider == nil {
		m.options.CheckProvider = checkProviderAdapter
	}
	m.state = state{Schema: Schema, Revision: 1, Providers: map[string]Provider{}, Environments: map[string]Environment{}, Preferences: Preferences{Defaults: map[string]string{}, Usage: map[string]uint64{}}, Leases: map[string]Lease{}}
	raw, err := os.ReadFile(filepath.Join(root, "state.json"))
	if err == nil {
		if len(raw) > stateLimit {
			cancel()
			return nil, fmt.Errorf("environment state exceeds its limit")
		}
		if err = json.Unmarshal(raw, &m.state); err != nil {
			cancel()
			return nil, err
		}
		if err = m.validateState(); err != nil {
			cancel()
			return nil, err
		}
		m.endStoppedWorkLeases()
	} else if !errors.Is(err, os.ErrNotExist) {
		cancel()
		return nil, err
	}
	if m.options.Managed && m.options.Acquirer == nil {
		m.options.Acquirer = NewManagedAcquirer(options.Host, ManagedAcquireOptions{Bootstrap: preparedBootstrap, Probe: m.options.Probe})
	}
	return m, nil
}

func (m *Manager) validateState() error {
	s := m.state
	if s.Schema != Schema || s.Revision == 0 || s.Providers == nil || s.Environments == nil || s.Leases == nil || s.Preferences.Defaults == nil || s.Preferences.Usage == nil {
		return fmt.Errorf("environment state schema differs")
	}
	providers := m.providersLocked()
	for id, p := range s.Providers {
		if id != p.ID || p.Builtin {
			return fmt.Errorf("invalid custom provider identity")
		}
		if err := ValidateProvider(p, providers); err != nil {
			return err
		}
	}
	for key, p := range s.ProviderVersions {
		if key != providerVersionKey(p.ID, p.Version) || p.Builtin {
			return fmt.Errorf("invalid stored provider version")
		}
		if err := ValidateProvider(p, providers); err != nil {
			return err
		}
	}
	for key, receipt := range s.ProviderPackages {
		if _, ok := s.ProviderVersions[key]; !ok || !sha256Pattern.MatchString(receipt.SHA256) || !sha256Pattern.MatchString(receipt.SignatureSHA256) || receipt.AuthorKey == "" || !ValidTarget(receipt.ConformanceTarget) || !filepath.IsAbs(receipt.Directory) {
			return fmt.Errorf("invalid provider package receipt")
		}
		rel, err := filepath.Rel(filepath.Join(m.root, "providers", receipt.SHA256), receipt.Directory)
		if err != nil || rel == "." || strings.ContainsAny(rel, "/\\") || rel == ".." {
			return fmt.Errorf("provider package receipt escapes its immutable bundle")
		}
	}
	for id, e := range s.Environments {
		if id != e.ID || !strings.HasPrefix(id, "env-") || !filepath.IsAbs(e.Executable) || !sha256Pattern.MatchString(e.SHA256) || !ValidTarget(e.Target) || e.Source != "system" && e.Source != "managed" && e.Source != "composite" {
			return fmt.Errorf("invalid stored environment")
		}
		if err := validateStoredTools(e.Tools); err != nil {
			return err
		}
		if err := validateCompositeState(m.root, e, s.Environments); err != nil {
			return err
		}
	}
	for provider, id := range s.Preferences.Defaults {
		if e, ok := s.Environments[id]; !ok || e.ProviderID != provider {
			return fmt.Errorf("environment default points at another provider")
		}
	}
	for id, l := range s.Leases {
		if id != l.ID || l.Owner == "" || s.Environments[l.EnvironmentID].ID == "" {
			return fmt.Errorf("invalid environment lease")
		}
	}
	return nil
}

// Leases of builds and preparations. Installed apps use other IDs.
var workLeasePrefixes = []string{"build:", "dependencies:", "tooling-", "bootstrap-"}

// endStoppedWorkLeases drops the leases of work that stopped with the previous
// process: it could not release them, and nothing else ever would.
func (m *Manager) endStoppedWorkLeases() {
	for id := range m.state.Leases {
		if slices.ContainsFunc(workLeasePrefixes, func(prefix string) bool { return strings.HasPrefix(id, prefix) }) {
			delete(m.state.Leases, id)
		}
	}
}

func cloneState(s state) state {
	raw, _ := json.Marshal(s)
	var result state
	_ = json.Unmarshal(raw, &result)
	return result
}
func (m *Manager) saveStateLocked(next state) error {
	if m.closed {
		return &Failure{Code: "host_stopping", Message: "Environment management is stopping."}
	}
	next.Revision = m.state.Revision + 1
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if len(raw) > stateLimit {
		return &Failure{Code: "state_limit", Message: "Environment state exceeds its storage limit."}
	}
	path := filepath.Join(m.root, "state.json")
	prior, priorErr := os.ReadFile(path)
	if priorErr != nil && !errors.Is(priorErr, os.ErrNotExist) {
		return priorErr
	}
	if err = m.options.WriteState(path, raw, stateLimit); err != nil {
		// Atomic rename may have succeeded before directory synchronization
		// failed. Never claim 'no effects' or reverse a later operation blindly.
		observed, readErr := os.ReadFile(path)
		if readErr == nil && bytes.Equal(observed, raw) {
			m.state = next
			return &Failure{Code: "outcome_unknown", Message: "Environment state changed but durable persistence could not be confirmed: " + err.Error()}
		}
		if readErr == nil && priorErr == nil && bytes.Equal(observed, prior) || errors.Is(readErr, os.ErrNotExist) && errors.Is(priorErr, os.ErrNotExist) {
			return err
		}
		return &Failure{Code: "outcome_unknown", Message: "Environment state could not be reconciled after a storage failure: " + err.Error()}
	}
	m.state = next
	return nil
}

func (m *Manager) providersLocked() []Provider {
	result := Builtins(m.options.Host)
	ids := make([]string, 0, len(m.state.Providers))
	for id := range m.state.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		result = append(result, m.state.Providers[id])
	}
	return m.withContainerCapabilitiesLocked(result)
}

func (m *Manager) providerLocked(id string) (Provider, error) {
	for _, p := range m.providersLocked() {
		if p.ID == id {
			return p, nil
		}
	}
	return Provider{}, &Failure{Code: "provider_unknown", Message: "The requested stack provider is not registered."}
}

func (m *Manager) Catalog(owner string) (Catalog, error) {
	return m.catalog(owner, false)
}

// AdminCatalog is for the authenticated host settings UI. Agent/MCP consumers
// use Catalog and keep their operation ownership boundary.
func (m *Manager) AdminCatalog() (Catalog, error) {
	return m.catalog("", true)
}

func (m *Manager) catalog(owner string, all bool) (Catalog, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	providers := m.providersLocked()
	for i := range providers {
		p := &providers[i]
		p.AllowedActions = []AllowedAction{{Name: "attach", Allowed: p.ID != "multidex.web"}}
		a := AllowedAction{Name: "prepare", ReasonCode: "preparation_unavailable", Message: "Automatic preparation is not available for this provider on this host."}
		if m.options.Acquirer != nil {
			a = m.options.Acquirer.Availability(*p, m.options.Host)
		}
		p.AllowedActions = append(p.AllowedActions, a)
		_, bundled := m.state.ProviderPackages[providerVersionKey(p.ID, p.Version)]
		p.AllowedActions = append(p.AllowedActions, AllowedAction{Name: "update_provider", Allowed: !p.Builtin}, AllowedAction{Name: "resource", Allowed: bundled})
	}
	environments := []Environment{}
	for _, e := range m.state.Environments {
		e.UsedBy = []string{}
		for _, l := range m.state.Leases {
			if l.EnvironmentID == e.ID {
				e.UsedBy = append(e.UsedBy, l.Owner)
			}
		}
		e.UsedBy = append(e.UsedBy, compositeDependents(m.state.Environments, e.ID)...)
		sort.Strings(e.UsedBy)
		e.AllowedActions = []AllowedAction{{Name: "set_default", Allowed: e.Status == "ready"}, {Name: "remove", Allowed: len(e.UsedBy) == 0}}
		if len(e.UsedBy) > 0 {
			e.AllowedActions[1].ReasonCode = "environment_in_use"
			e.AllowedActions[1].Message = "This environment is pinned by an application or build."
		}
		_, compositeAvailable := m.options.Acquirer.(CompositeAcquirer)
		e.AllowedActions = append(e.AllowedActions, AllowedAction{Name: "prepare_profile", Allowed: compositeAvailable && e.ProviderID == "multidex.php" && e.Source != "composite" && e.Status == "ready"})
		environments = append(environments, cloneEnvironment(e))
	}
	sort.Slice(environments, func(i, j int) bool { return environments[i].ID < environments[j].ID })
	ops, err := m.operationsLocked(owner, all)
	if err != nil {
		return Catalog{}, err
	}
	return Catalog{ProviderPackages: m.installedProviderPackagesLocked(), Docker: cloneDocker(m.state.Docker), Schema: Schema, Revision: m.state.Revision, HostTarget: m.options.Host.ID(), Providers: providers, Environments: environments, Preferences: cloneState(m.state).Preferences, Operations: ops, AllowedActions: []AllowedAction{{Name: "probe", Allowed: true}, {Name: "attach", Allowed: true}, {Name: "register_provider", Allowed: true}, {Name: "import_provider", Allowed: m.options.PackagePolicy != nil}}}, nil
}

func operationID(owner, requestID string) string {
	sum := sha256.Sum256([]byte(owner + "\x00" + requestID))
	return "op-" + hex.EncodeToString(sum[:])
}
func (m *Manager) operationPath(id string) (string, error) {
	if len(id) != 67 || !strings.HasPrefix(id, "op-") || !sha256Pattern.MatchString(id[3:]) {
		return "", &Failure{Code: "operation_unknown", Message: "Unknown environment operation."}
	}
	return filepath.Join(m.root, "operations", id+".json"), nil
}
func (m *Manager) readOperationLocked(id string) (operationRecord, error) {
	path, err := m.operationPath(id)
	if err != nil {
		return operationRecord{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return operationRecord{}, err
	}
	if len(raw) > operationLimit {
		return operationRecord{}, fmt.Errorf("operation exceeds its limit")
	}
	var rec operationRecord
	if err = json.Unmarshal(raw, &rec); err != nil {
		return rec, err
	}
	if rec.Schema != Schema || rec.Owner == "" || rec.View.ID != id || id != operationID(rec.Owner, rec.Request.RequestID) || rec.Fingerprint == "" {
		return rec, fmt.Errorf("invalid environment operation record")
	}
	return rec, nil
}
func (m *Manager) writeOperationLocked(rec operationRecord) error {
	p, err := m.operationPath(rec.View.ID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(p, raw, operationLimit)
}

func (m *Manager) observedOperationLocked(rec operationRecord) Operation {
	v := rec.View
	if (v.State == "queued" || v.State == "running" || v.State == "cancelling") && m.active[v.ID] == nil {
		if rec.Request.Action == "import_provider" {
			for key, receipt := range m.state.ProviderPackages {
				if receipt.OperationID == rec.View.ID && receipt.SHA256 == rec.Request.PackageSHA256 {
					if provider, ok := m.state.ProviderVersions[key]; ok {
						v.State, v.Phase, v.SideEffect, v.Cancellable = "completed", "completed", "committed", false
						v.ProviderID = provider.ID
						return v
					}
				}
			}
		}
		v.State = "unknown"
		v.Cancellable = false
		v.SideEffect = "unknown"
		v.Error = &Failure{Code: "operation_interrupted", Message: "The host restarted before this operation recorded a final outcome. Reconcile this operation before retrying."}
	}
	return v
}
func (m *Manager) operationsLocked(owner string, all bool) ([]Operation, error) {
	files, err := os.ReadDir(filepath.Join(m.root, "operations"))
	if err != nil {
		return nil, err
	}
	result := []Operation{}
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		rec, err := m.readOperationLocked(strings.TrimSuffix(file.Name(), ".json"))
		if err != nil {
			return nil, err
		}
		if all || rec.Owner == owner {
			result = append(result, m.observedOperationLocked(rec))
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.After(result[j].CreatedAt) })
	return result, nil
}

func (m *Manager) Operation(owner, id string) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.readOperationLocked(id)
	if err != nil || rec.Owner != owner {
		return Operation{}, &Failure{Code: "operation_unknown", Message: "Unknown environment operation."}
	}
	return m.observedOperationLocked(rec), nil
}
func (m *Manager) RequestOperation(owner, requestID string) (Operation, error) {
	return m.Operation(owner, operationID(owner, requestID))
}

func (m *Manager) Start(ctx context.Context, owner string, request Request) (Operation, error) {
	if err := ctx.Err(); err != nil {
		return Operation{}, err
	}
	if request.ProviderID == "multidex.docker" && request.Action != "probe" {
		return Operation{}, &Failure{Code: "external_technology", Message: "Docker is discovered only. Install, update and configure its engine outside Multidex."}
	}
	if owner == "" || len(owner) > 256 || request.RequestID == "" || len(request.RequestID) > 160 || strings.TrimSpace(request.RequestID) != request.RequestID {
		return Operation{}, &Failure{Code: "invalid_request", Message: "An owner and stable request_id are required."}
	}
	switch request.Action {
	case "probe", "attach", "prepare", "remove", "register_provider", "update_provider", "import_provider":
	default:
		return Operation{}, &Failure{Code: "unknown_action", Message: "Unknown environment action."}
	}
	if request.ProfileID != "" && request.Action != "prepare" {
		return Operation{}, &Failure{Code: "invalid_request", Message: "profile_id is only valid for preparation."}
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return Operation{}, err
	}
	sum := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(sum[:])
	id := operationID(owner, request.RequestID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Operation{}, &Failure{Code: "host_stopping", Message: "Environment management is stopping."}
	}
	if old, err := m.readOperationLocked(id); err == nil {
		if old.Owner != owner || old.Fingerprint != fingerprint {
			return Operation{}, &Failure{Code: "request_conflict", Message: "This request_id was already used with different arguments."}
		}
		return m.observedOperationLocked(old), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Operation{}, err
	}
	if len(m.active) >= 16 {
		return Operation{}, &Failure{Code: "operation_limit", Message: "Too many environment operations are active.", Retryable: true}
	}
	if (request.Action == "prepare" || request.Action == "attach") && request.ProviderVersion == "" {
		p, err := m.providerLocked(request.ProviderID)
		if err != nil {
			return Operation{}, err
		}
		request.ProviderVersion = p.Version
	}
	now := time.Now().UTC()
	rec := operationRecord{Schema: Schema, Owner: owner, Fingerprint: fingerprint, Request: request, View: Operation{ID: id, RequestID: request.RequestID, Action: request.Action, Origin: request.Origin, Project: request.Project, ProviderID: request.ProviderID, EnvironmentID: request.EnvironmentID, State: "queued", Phase: "planned", CreatedAt: now, UpdatedAt: now, SideEffect: "none", Cancellable: true}}
	if err = m.writeOperationLocked(rec); err != nil {
		return Operation{}, err
	}
	workCtx, cancel := context.WithCancel(m.ctx)
	m.active[id] = cancel
	m.wg.Add(1)
	go m.run(workCtx, rec)
	return rec.View, nil
}

func (m *Manager) Cancel(owner, id string) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.readOperationLocked(id)
	if err != nil || rec.Owner != owner {
		return Operation{}, &Failure{Code: "operation_unknown", Message: "Unknown environment operation."}
	}
	view := m.observedOperationLocked(rec)
	cancel := m.active[id]
	if !view.Cancellable || cancel == nil {
		return view, nil
	}
	rec.View.State = "cancelling"
	rec.View.UpdatedAt = time.Now().UTC()
	if err = m.writeOperationLocked(rec); err != nil {
		return Operation{}, err
	}
	cancel()
	return rec.View, nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		m.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}
