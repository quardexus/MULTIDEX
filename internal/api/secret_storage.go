// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	dexussrv "github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/qsign"
	"github.com/quardexus/multidex/internal/securematerial"
)

// secretStorage is this installation's secret storage as the security status
// reports it: where the data key
// lives, which secrets cannot be opened here, and the one-time migration.
type secretStorage struct {
	mu          sync.Mutex
	journal     string
	keys        map[string]keyState
	migrating   bool
	lastError   string
	lastAttempt time.Time
	// restart lists the keys that changed on disk while this process runs
	// (restored from a transfer file, or forgotten); they take effect at the
	// next start.
	restart map[string]bool
}

// requireRestart records a key that takes effect at the next start.
func (st *secretStorage) requireRestart(kind string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.restart == nil {
		st.restart = make(map[string]bool)
	}
	st.restart[kind] = true
}

func (st *secretStorage) restartKinds() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]string, 0, len(st.restart))
	for kind := range st.restart {
		out = append(out, kind)
	}
	sort.Strings(out)
	return out
}

func (st *secretStorage) setKey(state keyState) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.keys == nil {
		st.keys = make(map[string]keyState)
	}
	st.keys[state.Kind] = state
}

func (st *secretStorage) keyStates() []keyState {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]keyState, 0, len(st.keys))
	for _, kind := range []string{authorKeyKind, nodeIdentityKind, dexusP2PKind} {
		if state, ok := st.keys[kind]; ok {
			out = append(out, state)
		}
	}
	return out
}

// openSecretStorage decides this process's storage generation from the
// migration journal before any store reads a secret file.
func openSecretStorage(securityDir string) *secretStorage {
	// The placeholder that kept Dexus from making a new P2P key while its key
	// was locked is not a change of the old file: it goes before the journal
	// compares the old files.
	removeDexusIdentityPlaceholder(filepath.Join(securityDir, "dexus-p2p", "identity.json"))
	journal := filepath.Join(securityDir, securematerial.MigrationJournalName)
	state := securematerial.InspectMigration(journal)
	securematerial.ApplyMigrationState(state)
	switch {
	case state.Problem != "":
		log.Printf("Protected material: the migration journal cannot be read (%s); the old files are used until it can or the migration has run again", state.Problem)
	case state.State == "rerun":
		log.Printf("Protected material: %s changed since the migration (a rollback to an older Multidex); they use their old files until the migration converts them again", strings.Join(state.Changed, ", "))
	}
	return &secretStorage{journal: journal}
}

// secretMigrationSteps lists every secret file the migration converts.
func (s *Server) secretMigrationSteps() []securematerial.MigrationStep {
	var steps []securematerial.MigrationStep
	if s.providerStorePath != "" {
		steps = append(steps, inference.ProviderStoreMigration(s.providerStorePath))
	}
	if s.profileAuth != nil && s.profileAuth.storePath != "" {
		steps = append(steps, profileSessionMigration(s.profileAuth.storePath))
	}
	if s.userSecurityDir != "" {
		steps = append(steps, authorKeyMaterial(s.userSecurityDir).migrationStep())
	}
	if s.securityDir != "" {
		steps = append(steps, nodeIdentityMaterial(s.securityDir).migrationStep())
	}
	if s.dexusP2PDir != "" {
		steps = append(steps, dexusP2PMaterial(s.dexusP2PDir).migrationStep())
	}
	if s.moduleSecrets != nil {
		steps = append(steps, s.moduleSecrets.migrationStep())
	}
	return steps
}

// MigrateSecretStorage runs the one-time migration of this installation's
// secrets. The host calls it only after the
// new version proved itself: its update was accepted, or its first window or
// headless readiness reported in. A failure leaves everything on the old
// files; the migration runs again at the next start.
func (s *Server) MigrateSecretStorage() error {
	if s == nil || s.secrets == nil {
		return nil
	}
	s.secrets.mu.Lock()
	if s.secrets.migrating {
		s.secrets.mu.Unlock()
		return nil
	}
	s.secrets.migrating, s.secrets.lastAttempt = true, time.Now()
	s.secrets.mu.Unlock()
	state, err := securematerial.NewMigration(s.secrets.journal, s.secretMigrationSteps()).Run()
	s.secrets.mu.Lock()
	s.secrets.migrating = false
	if err != nil {
		s.secrets.lastError = oneLineError(err)
	} else {
		s.secrets.lastError = ""
	}
	s.secrets.mu.Unlock()
	if err != nil {
		log.Printf("Protected material: the migration to the new secret files did not finish (%v); the old files stay in use and it runs again at the next start", err)
		return err
	}
	if state.State == "completed" {
		log.Printf("Protected material: secrets are kept in the new files (%s); the old files stay for a rollback, plain ones until the next start", strings.Join(state.Upgraded, ", "))
	}
	return nil
}

// ── Dexus P2P key ────────────────────────────────────────────────────────────

// The embedded Dexus engine reads its P2P private key from a plaintext
// identity.json, which 0.7 kept on disk for good. After the migration the key
// lives sealed in identity.v2.json next to it; at every start Multidex writes
// the plaintext only for the moment Dexus loads it, then removes it.

const dexusIdentityPlaceholder = `{"public_key":"","private_key":"","created_at":"","multidex":"the Dexus P2P key is locked here; Multidex keeps it unchanged until it can be opened"}`

func dexusP2PMaterial(dataDir string) keyMaterial {
	plainPath := filepath.Join(dataDir, "identity.json")
	return keyMaterial{
		kind:     dexusP2PKind,
		oldPath:  plainPath,
		plainOld: true,
		validate: func(raw []byte) error {
			_, err := parseDexusIdentity(dataDir, raw)
			return err
		},
		info: func(raw []byte) (securematerial.SecretFileInfo, error) {
			identity, err := parseDexusIdentity(dataDir, raw)
			if err != nil {
				return securematerial.SecretFileInfo{}, err
			}
			return securematerial.SecretFileInfo{Kind: dexusP2PKind, PublicKey: identity.PublicString(), Fingerprint: identity.Fingerprint()}, nil
		},
	}
}

// parseDexusIdentity validates the plaintext identity file Dexus reads; the
// owner-only bridgeDir carries it to qsign without leaving it on disk.
func parseDexusIdentity(bridgeDir string, raw []byte) (*qsign.Identity, error) {
	var fields struct {
		PublicKey  string `json:"public_key"`
		PrivateKey string `json:"private_key"`
	}
	if json.Unmarshal(raw, &fields) != nil || fields.PublicKey == "" || fields.PrivateKey == "" {
		return nil, errors.New("not a Dexus identity")
	}
	return identityFromPlainFile(bridgeDir, raw)
}

// identityFromPlainFile parses raw with qsign without leaving it on disk.
func identityFromPlainFile(dir string, raw []byte) (*qsign.Identity, error) {
	var identity *qsign.Identity
	err := withIdentityBridge(dir, raw, func(path string) error {
		loaded, err := qsign.LoadOrCreate(path)
		identity = loaded
		return err
	})
	if err != nil {
		return nil, err
	}
	probe := []byte("multidex dexus identity probe")
	if !qsign.Verify(identity.PublicString(), probe, identity.Sign(probe)) {
		return nil, errors.New("Dexus identity public/private keys do not match")
	}
	return identity, nil
}

// prepareDexusP2PIdentity runs before the Dexus engine is created. It returns
// the function that finishes the key once the engine exists.
func (st *secretStorage) prepareDexusP2PIdentity(dataDir string) func(*dexussrv.Server) {
	m := dexusP2PMaterial(dataDir)
	plainPath := m.oldPath
	sealedPath := m.newPath()
	if err := purgeIdentityBridgeFiles(dataDir); err != nil {
		log.Printf("Protected material: could not remove a stale identity bridge in %s: %v", dataDir, err)
	}
	// A placeholder of a previous run never survives a start.
	removeDexusIdentityPlaceholder(plainPath)
	if !securematerial.KindUpgraded(dexusP2PKind) {
		// Before the migration the key stays where 0.7 keeps it.
		st.setKey(keyState{Kind: dexusP2PKind, State: "ok", File: filepath.Base(plainPath)})
		return func(*dexussrv.Server) {}
	}
	state := keyState{Kind: dexusP2PKind, File: filepath.Base(sealedPath)}
	plain, info, err := securematerial.ReadSecretFile(sealedPath, dexusP2PKind, maxPrivateIdentityBytes)
	switch {
	case err == nil:
		if validateErr := m.validate(plain); validateErr != nil {
			err = validateErr
			break
		}
		state.State, state.Fingerprint = "ok", info.Fingerprint
		if writeErr := securematerial.AtomicWrite(plainPath, plain, maxPrivateIdentityBytes); writeErr != nil {
			st.setKey(failedKeyState(state, writeErr))
			return func(*dexussrv.Server) {}
		}
	case securematerial.IsMissing(err):
		// Dexus creates the key (or keeps the plaintext of an older run);
		// it is sealed once the engine loaded it.
		state.State = "created"
		err = nil
	case securematerial.IsAnotherComputer(err):
		if moved, moveErr := securematerial.MoveAside(sealedPath); moveErr == nil {
			state.Aside = filepath.Base(moved)
		}
		_ = os.Remove(plainPath)
		state.State, state.AnotherComputer, state.Reason = "regenerated", true, oneLineError(err)
		err = nil
	}
	if err != nil {
		// Locked now or damaged: Dexus must not make a new key in its place.
		state = failedKeyState(state, err)
		_ = securematerial.AtomicWrite(plainPath, []byte(dexusIdentityPlaceholder), maxPrivateIdentityBytes)
		st.setKey(state)
		log.Printf("Protected material: the Dexus P2P key is %s (%s); Dexus P2P stays off", state.State, state.Reason)
		return func(*dexussrv.Server) {}
	}
	return func(engine *dexussrv.Server) {
		if engine == nil {
			// The engine was not created: the plaintext written for it goes.
			if state.State == "ok" {
				_ = os.Remove(plainPath)
			}
			st.setKey(state)
			return
		}
		st.setKey(finishDexusP2PIdentity(engine, m, state))
	}
}

func removeDexusIdentityPlaceholder(path string) {
	if raw, err := securematerial.ReadBounded(path, maxPrivateIdentityBytes); err == nil && bytes.Equal(raw, []byte(dexusIdentityPlaceholder)) {
		_ = os.Remove(path)
	}
}

// A startup failure must not leave a temporary plaintext copy behind.
// Keep a newly created identity recoverable by sealing and verifying it first.
func finishDexusP2PIdentity(engine http.Handler, m keyMaterial, state keyState) keyState {
	request := httptest.NewRequest(http.MethodGet, "/v1/p2p/status", nil)
	request.RemoteAddr = "127.0.0.1:1"
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		loadErr := fmt.Errorf("Dexus did not load its P2P key (HTTP %d)", recorder.Code)
		if state.State != "ok" {
			plain, err := securematerial.ReadBounded(m.oldPath, maxPrivateIdentityBytes)
			if err != nil {
				return failedKeyState(state, errors.Join(loadErr, err))
			}
			if err := m.writeNew(plain); err != nil {
				return failedKeyState(state, errors.Join(loadErr, err))
			}
			state.Fingerprint = m.fingerprint(plain)
		}
		if err := os.Remove(m.oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			loadErr = errors.Join(loadErr, err)
		}
		return failedKeyState(state, loadErr)
	}
	plain, err := securematerial.ReadBounded(m.oldPath, maxPrivateIdentityBytes)
	if err != nil {
		return failedKeyState(state, fmt.Errorf("read the Dexus P2P key: %w", err))
	}
	if state.State != "ok" {
		if err := m.validate(plain); err != nil {
			return failedKeyState(state, err)
		}
		if err := m.writeNew(plain); err != nil {
			log.Printf("Protected material: could not seal the Dexus P2P key (%v); its plaintext file stays until the next start", err)
			return failedKeyState(state, err)
		}
		state.Fingerprint = m.fingerprint(plain)
	}
	if err := os.Remove(m.oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Protected material: could not remove the plaintext Dexus P2P key: %v", err)
	}
	return state
}

// nodeKeyUnavailableMessage says why sharing is off without the node key.
const nodeKeyUnavailableMessage = "the node key of this Multidex cannot be opened here, so sharing with other computers is off until it is restored; see the security status"

// nodeKeyUnavailable answers 503 when the node key cannot be opened here:
// only what needs the key is refused.
func (s *Server) nodeKeyUnavailable(w http.ResponseWriter) bool {
	if s.identity != nil {
		return false
	}
	jsonErr(w, nodeKeyUnavailableMessage, http.StatusServiceUnavailable)
	return true
}

// ── Security status ──────────────────────────────────────────────────────────

// secretStatus is the read-only status of GET /api/v1/security/secrets: what
// the security settings and the "what to restore" window
// show.
type secretStatus struct {
	KeyStore securematerial.KeyStoreState `json:"key_store"`
	// AnotherComputer: secrets were sealed with a key the working key store
	// of this computer and user does not hold; this installation was copied
	// from another computer or user.
	AnotherComputer bool                           `json:"another_computer"`
	LockedTotal     int                            `json:"locked_total"`
	Locked          []securematerial.LockedSecrets `json:"locked"`
	Keys            []keyState                     `json:"keys"`
	Providers       []inference.LockedProvider     `json:"locked_providers"`
	Modules         []lockedModule                 `json:"locked_modules"`
	Profile         *profileUserInfo               `json:"locked_profile,omitempty"`
	Settings        secretSettingsStatus           `json:"settings"`
	Migration       secretMigrationStatus          `json:"migration"`
	// Forgettable counts the secrets "Forget unavailable secrets" would drop:
	// their key is not here, or they are damaged (never the ones locked only
	// because the key store is unavailable now).
	Forgettable int `json:"forgettable"`
	// RestartRequired: a key changed on disk (restored or forgotten) or opens
	// now that the key store answers; it takes effect at the next start.
	RestartRequired bool     `json:"restart_required"`
	RestartFor      []string `json:"restart_for"`
	// PublisherLocal: the publisher key belongs to this installation alone
	// (no Quardexus ID attestation), so a transfer file carries it.
	PublisherLocal bool                 `json:"publisher_local"`
	Transfer       secretTransferStatus `json:"transfer"`
	RestoreWindow  restoreWindowStatus  `json:"restore_window"`
}

// secretTransferStatus is what a transfer file made now would carry.
type secretTransferStatus struct {
	ProviderKeys  int  `json:"provider_keys"`
	PublisherKey  bool `json:"publisher_key"`
	ModuleSecrets int  `json:"module_secrets"`
}

type secretSettingsStatus struct {
	Problem     string `json:"problem,omitempty"`
	SaveBlocked bool   `json:"save_blocked"`
}

type secretMigrationStatus struct {
	State       string   `json:"state"`
	CompletedAt string   `json:"completed_at,omitempty"`
	Upgraded    []string `json:"upgraded,omitempty"`
	Changed     []string `json:"changed,omitempty"`
	Running     bool     `json:"running"`
	LastError   string   `json:"last_error,omitempty"`
	Problem     string   `json:"problem,omitempty"`
}

func (s *Server) handleSecretStatus(w http.ResponseWriter, _ *http.Request) {
	jsonOK(w, s.secretStatusSnapshot())
}

func (s *Server) secretStatusSnapshot() secretStatus {
	status := secretStatus{KeyStore: securematerial.KeyStatus(), Locked: []securematerial.LockedSecrets{}, Keys: []keyState{}, Providers: []inference.LockedProvider{}, Modules: []lockedModule{}}
	add := func(report securematerial.LockedSecrets) {
		if report.Empty() {
			return
		}
		status.Locked = append(status.Locked, report)
		status.LockedTotal += report.Locked + report.Damaged
		if report.AnotherComputer > 0 {
			status.AnotherComputer = true
		}
	}
	if s.providers != nil {
		store := s.providers.Store()
		add(store.LockedSecrets())
		status.Providers = append(status.Providers, store.LockedProviders()...)
	}
	if s.moduleSecrets != nil {
		report, modules := s.moduleSecrets.locked()
		add(report)
		status.Modules = modules
	}
	if s.profileAuth != nil {
		report, user := s.profileAuth.lockedSession()
		add(report)
		status.Profile = user
	}
	if s.secrets != nil {
		for _, key := range s.secrets.keyStates() {
			status.Keys = append(status.Keys, key)
			if key.AnotherComputer {
				status.AnotherComputer = true
			}
			if key.usable() {
				continue
			}
			report := securematerial.LockedSecrets{Kind: key.Kind, File: key.File}
			report.Count(key.err)
			add(report)
		}
		if m := s.publisherAttestation; m != nil && m.signers != nil {
			report := securematerial.LockedSecrets{Kind: publisherSignersKind, File: filepath.Base(m.signers.path)}
			report.Count(m.signers.problem())
			add(report)
		}
		add(s.lockedDevelopmentRecords())
		state := securematerial.InspectMigration(s.secrets.journal)
		s.secrets.mu.Lock()
		status.Migration = secretMigrationStatus{
			State: state.State, CompletedAt: state.CompletedAt, Upgraded: state.Upgraded, Changed: state.Changed,
			Running: s.secrets.migrating, LastError: s.secrets.lastError, Problem: state.Problem,
		}
		s.secrets.mu.Unlock()
	}
	if s.cfg != nil {
		s.cfgMu.RLock()
		status.Settings.Problem, status.Settings.SaveBlocked = s.cfg.SettingsProblem()
		s.cfgMu.RUnlock()
	}
	// A copied installation shows only while the key store itself works:
	// with a locked key store nothing can be told yet.
	status.AnotherComputer = status.AnotherComputer && status.KeyStore.Available
	for _, report := range status.Locked {
		status.Forgettable += report.KeyMissing + report.Damaged
	}
	status.RestartFor = []string{}
	if s.secrets != nil {
		status.RestartFor = s.secrets.restartKinds()
		if status.KeyStore.Available {
			// A key that was locked only because the key store did not answer
			// at the start opens at the next start.
			for _, key := range s.secrets.keyStates() {
				if securematerial.IsLocked(key.err) && !securematerial.IsKeyMissing(key.err) && !slices.Contains(status.RestartFor, key.Kind) {
					status.RestartFor = append(status.RestartFor, key.Kind)
				}
			}
		}
	}
	status.RestartRequired = len(status.RestartFor) > 0
	status.PublisherLocal = s.publisherIsLocal()
	if status.KeyStore.Available {
		if s.providers != nil {
			status.Transfer.ProviderKeys = s.providers.Store().TransferKeyCount()
		}
		status.Transfer.PublisherKey = s.hasTransferablePublisherKey()
		if s.moduleSecrets != nil {
			_, status.Transfer.ModuleSecrets = s.moduleSecrets.transferable()
		}
	}
	status.RestoreWindow = restoreWindowFor(status, s.restoreWindowSeen())
	return status
}

// hasTransferablePublisherKey reports whether a transfer file made now would
// carry the publisher key, without keeping the key.
func (s *Server) hasTransferablePublisherKey() bool {
	key := s.transferablePublisherKey()
	return key != nil
}
