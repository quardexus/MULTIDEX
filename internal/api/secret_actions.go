// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qsign"
	"github.com/quardexus/multidex/internal/securematerial"
)

// The write side of the security settings and the "what to restore" window.
// Every route here is an
// administrative route: module frames, app tokens and the isolated module
// origin are refused before dispatch (appScopeVerdict), remote clients need
// the admin token, and none of them answers with a secret.
//
//	POST /api/v1/security/secrets/retry           ask the key store again
//	POST /api/v1/security/secrets/forget          {"confirm":true}
//	POST /api/v1/security/secrets/restore-window  {"state":"..."} seen once
//	POST /api/v1/security/settings/reset          {"confirm":true}
//	POST /api/v1/security/transfer/export         {"password":"..."}
//	POST /api/v1/security/transfer/import         {"password":"...","content":"..."}

const (
	restoreWindowFileName    = "restore-window.json"
	restoreWindowFormat      = "multidex-restore-window-v1"
	maxSecretActionBodyBytes = 4 << 10
	// The file travels as a JSON string: its quotes and line ends are escaped,
	// so the request may be larger than the file the format bounds.
	maxTransferRequestBytes = 2*maxTransferFileBytes + 64<<10
)

func (s *Server) registerSecretStorageRoutes() {
	s.mux.HandleFunc("POST /api/v1/security/secrets/retry", s.handleSecretRetry)
	s.mux.HandleFunc("POST /api/v1/security/secrets/forget", s.handleSecretForget)
	s.mux.HandleFunc("POST /api/v1/security/secrets/restore-window", s.handleRestoreWindowSeen)
	s.mux.HandleFunc("POST /api/v1/security/settings/reset", s.handleSettingsReset)
	s.mux.HandleFunc("POST /api/v1/security/transfer/export", s.handleSecretTransferExport)
	s.mux.HandleFunc("POST /api/v1/security/transfer/import", s.handleSecretTransferImport)
}

// secretActionError answers a refusal with a code the interface translates.
func secretActionError(w http.ResponseWriter, status int, code, message string) {
	jsonStatus(w, status, map[string]string{"error": message, "code": code})
}

func (s *Server) keyStoreUsable(w http.ResponseWriter) bool {
	if securematerial.KeyStatus().Available {
		return true
	}
	secretActionError(w, http.StatusConflict, "key_store_unavailable", "the key store is locked or unavailable; unlock it and try again")
	return false
}

// ── Retry ────────────────────────────────────────────────────────────────────

// handleSecretRetry asks the key store again at once (after the person
// unlocked it) and reopens what can be reopened without a restart: provider
// keys open on their next use, a session locked only by the key store is read
// again. Keys loaded at startup open at the next start (restart_required).
func (s *Server) handleSecretRetry(w http.ResponseWriter, r *http.Request) {
	if !emptyOrObjectBody(w, r) {
		return
	}
	state := securematerial.RetryKeyStore()
	if state.Available && s.profileAuth != nil {
		s.profileAuth.reopenLockedSession()
	}
	jsonOK(w, s.secretStatusSnapshot())
}

// emptyOrObjectBody accepts an empty body or one JSON object, bounded.
func emptyOrObjectBody(w http.ResponseWriter, r *http.Request) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSecretActionBodyBytes))
	if err != nil {
		jsonErr(w, "the request body is too large", http.StatusRequestEntityTooLarge)
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		jsonErr(w, "the request body must be a JSON object", http.StatusBadRequest)
		return false
	}
	return true
}

// reopenLockedSession reads the saved session again when it was locked only
// because the key store was unavailable; a session sealed on another computer
// stays locked until a new sign-in replaces it.
func (m *profileAuthManager) reopenLockedSession() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionLocked == nil || m.refreshToken != "" || !securematerial.IsLocked(m.sessionLocked) || securematerial.IsKeyMissing(m.sessionLocked) {
		return
	}
	m.loaded = false
	m.loadLocked()
}

// ── Confirmed settings reset ─────────────────────────────────────────────────

func (s *Server) handleSettingsReset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Confirm bool `json:"confirm"`
	}
	if err := decodeStrictJSONBody(w, r, maxSecretActionBodyBytes, &body); err != nil || !body.Confirm {
		secretActionError(w, http.StatusBadRequest, "confirm_required", `resetting the settings needs {"confirm": true}`)
		return
	}
	if s.cfg == nil {
		secretActionError(w, http.StatusConflict, "nothing_to_reset", "there are no settings to reset")
		return
	}
	s.cfgMu.Lock()
	_, blocked := s.cfg.SettingsProblem()
	var err error
	if blocked {
		err = s.cfg.ConfirmReset()
	}
	s.cfgMu.Unlock()
	if !blocked {
		secretActionError(w, http.StatusConflict, "nothing_to_reset", "the saved settings were read; there is nothing to reset")
		return
	}
	if err != nil {
		secretActionError(w, http.StatusInternalServerError, "reset_failed", "the settings could not be reset: "+oneLineError(err))
		return
	}
	log.Printf("Settings: the person confirmed resetting the settings that could not be read; the unreadable files were kept aside")
	jsonOK(w, s.secretStatusSnapshot())
}

// ── Restore window: shown once per state ─────────────────────────────────────

type restoreWindowStatus struct {
	// Kind is "another_computer", "key_store_locked" or "" (nothing to show).
	Kind string `json:"kind"`
	// State identifies what the window would show; it changes when that does.
	State string `json:"state,omitempty"`
	// Show: the window has something to say and was not dismissed for this
	// state yet.
	Show bool `json:"show"`
}

type restoreWindowRecord struct {
	Format string `json:"format"`
	Seen   string `json:"seen"`
	SeenAt string `json:"seen_at"`
}

func (s *Server) restoreWindowPath() string {
	if s.securityDir == "" {
		return ""
	}
	return filepath.Join(s.securityDir, restoreWindowFileName)
}

func (s *Server) restoreWindowSeen() string {
	path := s.restoreWindowPath()
	if path == "" {
		return ""
	}
	raw, err := securematerial.ReadBounded(path, maxSecretActionBodyBytes)
	if err != nil {
		return ""
	}
	var record restoreWindowRecord
	if json.Unmarshal(raw, &record) != nil || record.Format != restoreWindowFormat {
		return ""
	}
	return record.Seen
}

func (s *Server) handleRestoreWindowSeen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		State string `json:"state"`
	}
	if err := decodeStrictJSONBody(w, r, maxSecretActionBodyBytes, &body); err != nil || !restoreStateRe(body.State) {
		jsonErr(w, "a restore window state is required", http.StatusBadRequest)
		return
	}
	path := s.restoreWindowPath()
	if path == "" {
		jsonErr(w, "this Multidex has no security directory", http.StatusConflict)
		return
	}
	raw, err := json.Marshal(restoreWindowRecord{Format: restoreWindowFormat, Seen: body.State, SeenAt: time.Now().UTC().Format(time.RFC3339)})
	if err == nil {
		err = securematerial.AtomicWrite(path, raw, maxSecretActionBodyBytes)
	}
	if err != nil {
		jsonErr(w, "could not remember the window: "+oneLineError(err), http.StatusInternalServerError)
		return
	}
	jsonOK(w, map[string]string{"status": "ok"})
}

func restoreStateRe(state string) bool {
	if len(state) != 32 {
		return false
	}
	_, err := hex.DecodeString(state)
	return err == nil
}

// restoreWindowFor decides what the window says for a status. The rows are
// only what did not move: the Quardexus ID sign-in, provider keys, the secret
// variables of modules, the publisher key of a local publisher, and the new
// node key.
func restoreWindowFor(status secretStatus, seen string) restoreWindowStatus {
	if !status.KeyStore.Available {
		// "Unlock it and press Retry" is for a key store that is locked now; a
		// key file that cannot be used is not unlocked, and Settings says so.
		if status.KeyStore.Location == securematerial.LocationFile {
			return restoreWindowStatus{}
		}
		window := restoreWindowStatus{Kind: "key_store_locked", State: restoreFingerprint("key_store_locked", status.KeyStore.Location)}
		window.Show = window.State != seen
		return window
	}
	if !status.AnotherComputer {
		return restoreWindowStatus{}
	}
	var parts []string
	for _, report := range status.Locked {
		switch report.Kind {
		case "profile", "providers", moduleSecretsKind:
			parts = append(parts, fmt.Sprintf("%s:%d:%d:%t", report.Kind, report.Locked, report.Damaged, report.WholeFile))
		}
	}
	if status.Profile != nil {
		parts = append(parts, "user:"+status.Profile.Username)
	}
	for _, provider := range status.Providers {
		parts = append(parts, "provider:"+provider.ID)
	}
	for _, module := range status.Modules {
		parts = append(parts, "module:"+module.Module+":"+strings.Join(module.Names, ","))
	}
	for _, key := range status.Keys {
		switch {
		case key.Kind == authorKeyKind && key.State == "locked" && key.AnotherComputer && status.PublisherLocal:
			parts = append(parts, "author:"+key.File)
		case (key.Kind == nodeIdentityKind || key.Kind == dexusP2PKind) && key.State == "regenerated" && key.AnotherComputer:
			parts = append(parts, "exchange:"+key.Kind+":"+key.Fingerprint)
		}
	}
	if len(parts) == 0 {
		return restoreWindowStatus{}
	}
	sort.Strings(parts)
	window := restoreWindowStatus{Kind: "another_computer", State: restoreFingerprint(append([]string{"another_computer"}, parts...)...)}
	window.Show = window.State != seen
	return window
}

func restoreFingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// ── Forget unavailable secrets ───────────────────────────────────────────────

// secretForgetResult says what was forgotten; every whole file was kept aside
// (renamed), never deleted.
type secretForgetResult struct {
	Providers   int      `json:"providers"`
	Profile     int      `json:"profile"`
	Keys        []string `json:"keys"`
	Development int      `json:"development"`
	Modules     int      `json:"modules"`
	KeptAside   []string `json:"kept_aside"`
}

func (r secretForgetResult) total() int {
	return r.Providers + r.Profile + len(r.Keys) + r.Development + r.Modules
}

// handleSecretForget stops keeping the secrets that cannot be opened on this
// computer: their key is not here, or they are damaged. Secrets
// that open are never touched, nothing is forgotten while the key store is
// only locked, and every file is kept aside instead of deleted.
func (s *Server) handleSecretForget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Confirm bool `json:"confirm"`
	}
	if err := decodeStrictJSONBody(w, r, maxSecretActionBodyBytes, &body); err != nil || !body.Confirm {
		secretActionError(w, http.StatusBadRequest, "confirm_required", `forgetting secrets needs {"confirm": true}`)
		return
	}
	if !s.keyStoreUsable(w) {
		return
	}
	result, err := s.forgetUnavailableSecrets()
	if err != nil {
		secretActionError(w, http.StatusInternalServerError, "forget_failed", "some secrets could not be forgotten: "+oneLineError(err))
		return
	}
	if result.total() > 0 {
		log.Printf("Protected material: the person forgot the secrets that cannot be opened here (%d provider key(s), %d session(s), keys %v, %d development record(s), %d secret variable(s) of modules)",
			result.Providers, result.Profile, result.Keys, result.Development, result.Modules)
	}
	jsonOK(w, map[string]interface{}{"forgotten": result, "status": s.secretStatusSnapshot()})
}

func (s *Server) forgetUnavailableSecrets() (secretForgetResult, error) {
	result := secretForgetResult{Keys: []string{}, KeptAside: []string{}}
	var problems []error
	if s.providers != nil {
		forgotten, err := s.providers.Store().ForgetUnavailable()
		result.Providers = forgotten.Providers + len(forgotten.Files)
		result.KeptAside = append(result.KeptAside, forgotten.Files...)
		if err != nil {
			problems = append(problems, fmt.Errorf("providers: %w", err))
		}
	}
	if s.profileAuth != nil {
		count, aside, err := s.profileAuth.forgetUnavailableSessions()
		result.Profile = count
		result.KeptAside = append(result.KeptAside, aside...)
		if err != nil {
			problems = append(problems, fmt.Errorf("profile: %w", err))
		}
	}
	if s.moduleSecrets != nil {
		count, aside, err := s.moduleSecrets.forgetUnavailable()
		if err != nil {
			problems = append(problems, fmt.Errorf("secret variables of modules: %w", err))
		}
		if result.Modules = count; aside != "" {
			result.KeptAside = append(result.KeptAside, aside)
		}
	}
	if s.secrets != nil {
		for _, key := range s.secrets.keyStates() {
			if key.usable() || key.State == "restored" || key.State == "forgotten" || !inference.Forgettable(key.err) {
				continue
			}
			material, ok := s.keyMaterialOf(key.Kind)
			if !ok {
				continue
			}
			aside, err := forgetKeyMaterialFiles(material)
			if err != nil {
				problems = append(problems, fmt.Errorf("%s: %w", key.Kind, err))
				continue
			}
			result.KeptAside = append(result.KeptAside, aside...)
			result.Keys = append(result.Keys, key.Kind)
			s.secrets.setKey(keyState{Kind: key.Kind, State: "forgotten", File: key.File})
			s.secrets.requireRestart(key.Kind)
		}
	}
	if m := s.publisherAttestation; m != nil && m.signers != nil {
		aside, err := m.signers.forget(false)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", publisherSignersKind, err))
		}
		if aside != "" {
			result.KeptAside = append(result.KeptAside, filepath.Base(aside))
			result.Keys = append(result.Keys, publisherSignersKind)
		}
	}
	count, aside, err := s.forgetUnavailableDevelopmentRecords()
	result.Development = count
	result.KeptAside = append(result.KeptAside, aside...)
	if err != nil {
		problems = append(problems, fmt.Errorf("development records: %w", err))
	}
	return result, errors.Join(problems...)
}

// keyMaterialOf names the files of one private key of this installation.
func (s *Server) keyMaterialOf(kind string) (keyMaterial, bool) {
	switch {
	case kind == authorKeyKind && s.userSecurityDir != "":
		return authorKeyMaterial(s.userSecurityDir), true
	case kind == nodeIdentityKind && s.securityDir != "":
		return nodeIdentityMaterial(s.securityDir), true
	case kind == dexusP2PKind && s.dexusP2PDir != "":
		return dexusP2PMaterial(s.dexusP2PDir), true
	}
	return keyMaterial{}, false
}

// forgetKeyMaterialFiles keeps aside every file of a key that cannot be
// opened here (the new file and the old one), so that the next start creates
// a new key; a file that opens is never moved.
func forgetKeyMaterialFiles(m keyMaterial) ([]string, error) {
	var aside []string
	for _, path := range []string{m.newPath(), m.oldPath} {
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		var plain []byte
		var readErr error
		switch {
		case path == m.newPath():
			plain, _, readErr = securematerial.ReadSecretFile(path, m.kind, maxPrivateIdentityBytes)
		case m.plainOld:
			// The plaintext Dexus file exists only while Dexus loads it, or as
			// the placeholder of a locked key; neither is a sealed secret.
			continue
		default:
			plain, readErr = securematerial.Read(path, maxPrivateIdentityBytes)
		}
		if readErr == nil && m.validate != nil {
			// A file that opens but holds no valid key is damaged.
			if validateErr := m.validate(plain); validateErr != nil {
				readErr = fmt.Errorf("%w: %v", securematerial.ErrCorrupt, validateErr)
			}
		}
		wipe(plain)
		if readErr == nil || !inference.Forgettable(readErr) {
			continue
		}
		moved, err := securematerial.MoveAside(path)
		if err != nil {
			return aside, err
		}
		aside = append(aside, filepath.Base(moved))
	}
	return aside, nil
}

// forgetUnavailableSessions drops the saved sign-ins whose refresh token
// cannot be opened here and keeps aside a session file that cannot be read at
// all. Sessions that open are kept.
func (m *profileAuthManager) forgetUnavailableSessions() (int, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadLocked()
	if m.storePath == "" {
		return 0, nil, nil
	}
	count := 0
	var aside []string
	err := securematerial.AccessSecretFiles(profileSessionKind, func(upgraded bool) error {
		path := m.sessionFile(upgraded)
		if _, statErr := os.Lstat(path); statErr == nil {
			if !upgraded {
				if _, err := securematerial.Read(path, maxProfileSessionBytes); err != nil && inference.Forgettable(err) {
					moved, moveErr := securematerial.MoveAside(path)
					if moveErr != nil {
						return moveErr
					}
					aside = append(aside, filepath.Base(moved))
					count++
				}
			} else {
				dropped, moved, err := forgetOpenSessionFile(path)
				if err != nil {
					return err
				}
				count += dropped
				if moved != "" {
					aside = append(aside, moved)
				}
			}
		}
		// After the migration an old session file that could not be opened
		// stays next to the new one; it is of no use on this computer.
		if upgraded && m.refreshToken == "" {
			if _, err := securematerial.Read(m.storePath, maxProfileSessionBytes); err != nil && !securematerial.IsMissing(err) && inference.Forgettable(err) {
				moved, moveErr := securematerial.MoveAside(m.storePath)
				if moveErr != nil {
					return moveErr
				}
				aside = append(aside, filepath.Base(moved))
				count++
			}
		}
		return nil
	})
	if err == nil && count > 0 && m.refreshToken == "" {
		m.sessionLocked, m.lockedUser = nil, nil
	}
	return count, aside, err
}

// forgetOpenSessionFile removes the sessions of an open session file whose
// tokens cannot be opened here; an unparseable file is kept aside whole.
func forgetOpenSessionFile(path string) (int, string, error) {
	raw, err := securematerial.ReadBounded(path, maxProfileSessionBytes)
	if err != nil {
		return 0, "", nil
	}
	var file profileSessionFile
	if json.Unmarshal(raw, &file) != nil || file.Version != profileSessionVersionOpen {
		moved, err := securematerial.MoveAside(path)
		if err != nil {
			return 0, "", err
		}
		return 1, filepath.Base(moved), nil
	}
	dropped := 0
	for address, session := range file.Sessions {
		if _, err := securematerial.Open(session.RefreshToken); err != nil && inference.Forgettable(err) {
			delete(file.Sessions, address)
			dropped++
		}
	}
	if dropped == 0 {
		return 0, "", nil
	}
	if len(file.Sessions) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, "", err
		}
		return dropped, "", nil
	}
	encoded, err := json.Marshal(file)
	if err != nil {
		return 0, "", err
	}
	return dropped, "", securematerial.AtomicWrite(path, encoded, maxProfileSessionBytes)
}

// forgetUnavailableDevelopmentRecords keeps aside the saved MCP development
// operations whose continuation tokens cannot be opened here.
func (s *Server) forgetUnavailableDevelopmentRecords() (int, []string, error) {
	if s.securityDir == "" {
		return 0, nil, nil
	}
	root := filepath.Join(s.securityDir, "mcp-development")
	var paths []string
	checked := 0
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || checked >= 2000 {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			return nil
		}
		checked++
		if _, err := securematerial.Read(path, mcpDevelopmentRecordLimit); err != nil && !securematerial.IsMissing(err) && inference.Forgettable(err) {
			paths = append(paths, path)
		}
		return nil
	})
	var aside []string
	for _, path := range paths {
		moved, err := securematerial.MoveAside(path)
		if err != nil {
			return len(aside), aside, err
		}
		aside = append(aside, filepath.Base(moved))
	}
	return len(aside), aside, nil
}

// ── Transfer: export ─────────────────────────────────────────────────────────

// publisherIsLocal: the publisher key is this installation's alone. Once a
// Quardexus ID account uses it, it does not travel in a transfer file.
func (s *Server) publisherIsLocal() bool {
	if s.userSecurityDir == "" {
		return true
	}
	if _, err := os.Lstat(filepath.Join(s.userSecurityDir, authorAttestationFileName)); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	m := s.publisherAttestation
	return m == nil || m.signers == nil || !m.signers.baseMayBelongToAccount()
}

// readAuthorKeyFile reads the publisher key of the current generation without
// ever creating one: the new file, or the old one the migration kept.
func readAuthorKeyFile(m keyMaterial, upgraded bool) ([]byte, error) {
	var plain []byte
	var err error
	if upgraded {
		plain, _, err = securematerial.ReadSecretFile(m.newPath(), m.kind, maxPrivateIdentityBytes)
		if securematerial.IsMissing(err) {
			plain, err = securematerial.Read(m.oldPath, maxPrivateIdentityBytes)
		}
	} else {
		plain, err = securematerial.Read(m.oldPath, maxPrivateIdentityBytes)
	}
	if err != nil {
		return nil, err
	}
	if validateErr := m.validate(plain); validateErr != nil {
		return nil, fmt.Errorf("%w: %v", securematerial.ErrCorrupt, validateErr)
	}
	return plain, nil
}

// transferablePublisherKey returns the publisher key a transfer file may
// carry: only while the publisher is local and the key opens here.
func (s *Server) transferablePublisherKey() *transferPublisherKey {
	if s.userSecurityDir == "" || !s.publisherIsLocal() {
		return nil
	}
	m := authorKeyMaterial(s.userSecurityDir)
	var plain []byte
	_ = securematerial.AccessSecretFiles(authorKeyKind, func(upgraded bool) error {
		plain, _ = readAuthorKeyFile(m, upgraded)
		return nil
	})
	if plain == nil {
		return nil
	}
	key, err := installer.ParseAuthorKey(plain)
	if err != nil {
		return nil
	}
	return &transferPublisherKey{PEM: string(plain), Fingerprint: qsign.Fingerprint(key.Public().(ed25519.PublicKey))}
}

func providerToTransfer(provider inference.ProviderConfig) transferProvider {
	return transferProvider{
		ID: provider.ID, Type: provider.Type, Name: provider.Name, BaseURL: provider.BaseURL, Model: provider.Model,
		MaxTokens: provider.MaxTokens, TimeoutSeconds: provider.TimeoutSeconds, APIKey: provider.APIKey, ExtraHeaders: provider.ExtraHeaders,
	}
}

func transferToProvider(provider transferProvider) inference.ProviderConfig {
	return inference.ProviderConfig{
		ID: provider.ID, Type: provider.Type, Name: provider.Name, BaseURL: provider.BaseURL, Model: provider.Model,
		MaxTokens: provider.MaxTokens, TimeoutSeconds: provider.TimeoutSeconds, APIKey: provider.APIKey, ExtraHeaders: provider.ExtraHeaders,
	}
}

type secretTransferExport struct {
	Filename  string           `json:"filename"`
	Content   string           `json:"content"`
	Size      int              `json:"size"`
	CreatedAt string           `json:"created_at"`
	Contents  transferContents `json:"contents"`
	// LockedProviders counts the providers whose keys cannot be opened here
	// and so are not in the file.
	LockedProviders int `json:"locked_providers"`
}

func (s *Server) handleSecretTransferExport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeStrictJSONBody(w, r, maxSecretActionBodyBytes, &body); err != nil {
		secretActionError(w, http.StatusBadRequest, "bad_request", "a password is required")
		return
	}
	if _, err := normalizeTransferPassword(body.Password); err != nil {
		secretActionError(w, http.StatusBadRequest, transferErrorCode(err), err.Error())
		return
	}
	if !s.keyStoreUsable(w) {
		return
	}
	payload := transferPayload{Providers: []transferProvider{}}
	locked := 0
	if s.providers != nil {
		providers, carried, err := s.providers.Store().TransferableProviders()
		if err != nil {
			secretActionError(w, http.StatusConflict, "providers_unreadable", "the saved providers cannot be read here, so their keys cannot be transferred")
			return
		}
		locked = carried
		for _, provider := range providers {
			payload.Providers = append(payload.Providers, providerToTransfer(provider))
		}
	}
	payload.PublisherKey = s.transferablePublisherKey()
	if s.moduleSecrets != nil {
		payload.Modules, _ = s.moduleSecrets.transferable()
	}
	if payload.contents() == (transferContents{}) {
		secretActionError(w, http.StatusConflict, "nothing_to_transfer", "there are no secrets to transfer")
		return
	}
	now := time.Now()
	content, header, err := encodeSecretTransfer(r.Context(), body.Password, payload, now, nil)
	wipeTransferPayload(&payload)
	if err != nil {
		if code := transferErrorCode(err); code != "" {
			secretActionError(w, http.StatusBadRequest, code, err.Error())
			return
		}
		secretActionError(w, http.StatusInternalServerError, "export_failed", "the transfer file could not be made")
		return
	}
	log.Printf("Secrets transfer: made a transfer file with %d provider key(s), %d secret variable(s) of modules%s", header.Contents.ProviderKeys, header.Contents.ModuleSecrets,
		map[bool]string{true: " and the publisher key", false: ""}[header.Contents.PublisherKey])
	w.Header().Set("Cache-Control", "no-store")
	jsonOK(w, secretTransferExport{
		Filename: transferFileName(now), Content: string(content), Size: len(content),
		CreatedAt: header.CreatedAt, Contents: header.Contents, LockedProviders: locked,
	})
}

// wipeTransferPayload drops the secrets of a payload as soon as it is sealed.
func wipeTransferPayload(payload *transferPayload) {
	for i := range payload.Providers {
		payload.Providers[i].APIKey = ""
		payload.Providers[i].ExtraHeaders = nil
	}
	payload.PublisherKey, payload.Modules = nil, nil
}

// ── Transfer: import ─────────────────────────────────────────────────────────

type secretTransferImport struct {
	Providers inference.ProviderImport `json:"providers"`
	// PublisherKey is "restored" (written; it signs after a restart),
	// "unchanged" (this installation has the same key), "kept" (this
	// installation keeps its own working key) or "none" (not in the file).
	PublisherKey string             `json:"publisher_key"`
	Modules      moduleSecretImport `json:"modules"`
	// OldFileAside names the old provider file of another computer that the
	// transfer replaced and that was kept aside.
	OldFileAside    string       `json:"old_file_aside,omitempty"`
	RestartRequired bool         `json:"restart_required"`
	Status          secretStatus `json:"status"`
}

func (s *Server) handleSecretTransferImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
		Content  string `json:"content"`
	}
	if err := decodeStrictJSONBody(w, r, maxTransferRequestBytes, &body); err != nil {
		secretActionError(w, http.StatusBadRequest, "damaged_file", "the request must carry the file and its password")
		return
	}
	if !s.keyStoreUsable(w) {
		return
	}
	payload, header, err := decodeSecretTransfer(r.Context(), []byte(body.Content), body.Password)
	if err != nil {
		code := transferErrorCode(err)
		if code == "" {
			secretActionError(w, http.StatusInternalServerError, "import_failed", "the transfer file could not be read")
			return
		}
		secretActionError(w, http.StatusBadRequest, code, err.Error())
		return
	}
	defer wipeTransferPayload(&payload)
	providers := make([]inference.ProviderConfig, 0, len(payload.Providers))
	for _, provider := range payload.Providers {
		providers = append(providers, transferToProvider(provider))
	}
	if _, err := inference.ValidateTransferProviders(providers); err != nil {
		secretActionError(w, http.StatusBadRequest, "damaged_file", "the transfer file holds an invalid provider; nothing was changed")
		return
	}
	var publisherPEM []byte
	if payload.PublisherKey != nil {
		if _, err := installer.ParseAuthorKey([]byte(payload.PublisherKey.PEM)); err != nil {
			secretActionError(w, http.StatusBadRequest, "damaged_file", "the transfer file holds an invalid publisher key; nothing was changed")
			return
		}
		publisherPEM = []byte(payload.PublisherKey.PEM)
	}
	result := secretTransferImport{
		Providers:    inference.ProviderImport{Replaced: []string{}, Added: []string{}, Kept: []string{}},
		PublisherKey: "none",
		Modules:      moduleSecretImport{Skipped: []string{}},
	}
	if len(providers) > 0 {
		if s.providers == nil {
			secretActionError(w, http.StatusConflict, "providers_unreadable", "this Multidex has no provider store")
			return
		}
		imported, err := s.providers.Store().ImportProviders(providers)
		if err != nil {
			secretActionError(w, http.StatusConflict, "providers_unreadable", "the saved providers cannot be changed here; nothing was changed: "+oneLineError(err))
			return
		}
		result.Providers = imported
		if imported.Changed() {
			if moved, err := s.providers.Store().SupersedeUnreadableOldFile(); err == nil {
				result.OldFileAside = moved
			} else {
				log.Printf("Secrets transfer: the old provider file of another computer stays where it is: %v", err)
			}
		}
	}
	if s.moduleSecrets != nil {
		result.Modules = s.importModuleSecrets(payload.Modules)
	}
	if publisherPEM != nil {
		outcome, err := s.restoreAuthorKey(publisherPEM)
		wipe(publisherPEM)
		if err != nil {
			secretActionError(w, http.StatusInternalServerError, "publisher_key_failed",
				fmt.Sprintf("the provider keys were loaded (%d replaced, %d added), but the publisher key could not be written: %s",
					len(result.Providers.Replaced), len(result.Providers.Added), oneLineError(err)))
			return
		}
		result.PublisherKey = outcome
	}
	log.Printf("Secrets transfer: loaded a transfer file made %s (%d provider key(s): %d replaced, %d added, %d kept; %d secret variable(s) of modules: %d loaded, %d kept; publisher key %s)",
		header.CreatedAt, len(payload.Providers), len(result.Providers.Replaced), len(result.Providers.Added), len(result.Providers.Kept),
		header.Contents.ModuleSecrets, result.Modules.Loaded, result.Modules.Kept, result.PublisherKey)
	result.Status = s.secretStatusSnapshot()
	result.RestartRequired = result.Status.RestartRequired
	jsonOK(w, result)
}

// restoreAuthorKey writes the publisher key of a transfer file when this
// installation has no publisher key it can use: the files that cannot be
// opened here are kept aside first. A working key of this installation is
// never replaced (every app it signed would look captured). The running
// process keeps signing without a key until it restarts.
func (s *Server) restoreAuthorKey(pemKey []byte) (string, error) {
	if s.userSecurityDir == "" {
		return "", errors.New("this Multidex has no security directory")
	}
	imported, err := installer.ParseAuthorKey(pemKey)
	if err != nil {
		return "", err
	}
	m := authorKeyMaterial(s.userSecurityDir)
	outcome := ""
	file := ""
	err = securematerial.AccessSecretFiles(authorKeyKind, func(upgraded bool) error {
		current, readErr := readAuthorKeyFile(m, upgraded)
		switch {
		case readErr == nil:
			existing, parseErr := installer.ParseAuthorKey(current)
			if parseErr == nil && existing.Equal(imported) {
				outcome = "unchanged"
			} else {
				outcome = "kept"
			}
			return nil
		case securematerial.IsLocked(readErr) && !securematerial.IsKeyMissing(readErr):
			return fmt.Errorf("the key store is unavailable: %w", readErr)
		}
		for _, path := range []string{m.newPath(), m.oldPath} {
			if _, statErr := os.Lstat(path); statErr != nil {
				continue
			}
			var probe error
			if path == m.newPath() {
				_, _, probe = securematerial.ReadSecretFile(path, m.kind, maxPrivateIdentityBytes)
			} else {
				_, probe = securematerial.Read(path, maxPrivateIdentityBytes)
			}
			if probe == nil {
				// A readable old file next to an unreadable new one stays the
				// rollback cushion.
				continue
			}
			if !inference.Forgettable(probe) {
				return fmt.Errorf("the key store is unavailable: %w", probe)
			}
			if _, moveErr := securematerial.MoveAside(path); moveErr != nil {
				return fmt.Errorf("keep the unreadable publisher key aside: %w", moveErr)
			}
		}
		if upgraded {
			file = filepath.Base(m.newPath())
			if writeErr := m.writeNew(pemKey); writeErr != nil {
				return writeErr
			}
		} else {
			file = filepath.Base(m.oldPath)
			if writeErr := securematerial.WriteLegacy(m.oldPath, pemKey, maxPrivateIdentityBytes); writeErr != nil {
				return writeErr
			}
			verified, verifyErr := securematerial.Read(m.oldPath, maxPrivateIdentityBytes)
			if verifyErr != nil || !bytes.Equal(verified, pemKey) {
				return errors.New("verify the restored publisher key")
			}
		}
		outcome = "restored"
		return nil
	})
	if err != nil {
		return "", err
	}
	if m := s.publisherAttestation; outcome == "restored" && m != nil && m.signers != nil {
		// The account keys were sealed with the same lost data key.
		if _, forgetErr := m.signers.forget(true); forgetErr != nil {
			log.Printf("Protected material: the publisher keys of accounts stay unavailable: %v", forgetErr)
		}
	}
	if outcome == "restored" && s.secrets != nil {
		s.secrets.setKey(keyState{Kind: authorKeyKind, State: "restored", File: file, Fingerprint: qsign.Fingerprint(imported.Public().(ed25519.PublicKey))})
		s.secrets.requireRestart(authorKeyKind)
	}
	return outcome, nil
}
