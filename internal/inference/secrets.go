// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// secrets.go persists API-provider configurations in the installation's
// security root. The provider list is open and every key and header set is
// sealed on its own: agent-providers.v2.json holds keystore-v1 values once the
// installation's secrets are migrated, and the sealed 0.7 file
// agent-providers.json is used until then. The HTTP API only ever reports
// has_key/header names, never secret values.
package inference

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/quardexus/multidex/internal/securematerial"
)

// ProviderConfig is one configured API provider.
type ProviderConfig struct {
	ID             string `json:"id"`
	Type           string `json:"type"` // "anthropic" | "openai" (compatible APIs) | "ollama" (native /api)
	Name           string `json:"name"`
	BaseURL        string `json:"base_url,omitempty"`
	Model          string `json:"model,omitempty"`
	APIKey         string `json:"api_key,omitempty"`
	MaxTokens      int    `json:"max_tokens,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
	// ExtraHeaders are sent verbatim with every request — for providers that
	// need non-standard auth or attribution headers (Azure `api-key`,
	// OpenRouter `HTTP-Referer`/`X-Title`, ...).
	ExtraHeaders map[string]string `json:"extra_headers,omitempty"`
}

// Settings holds shared provider configuration and Smart Memory preferences.
type Settings struct {
	ResultReviewEnabled bool             `json:"result_review_enabled,omitempty"`
	AuthorName          string           `json:"author_name,omitempty"`
	Providers           []ProviderConfig `json:"providers"`
	SmartMemoryEnabled  bool             `json:"smart_memory_enabled,omitempty"`
	// SelfImprovement records and offers lessons from hard-won turns. It is
	// in effect only while Smart Memory is on; switching memory off keeps this
	// choice and every lesson, and only suspends the mechanism.
	SelfImprovement bool `json:"self_improvement,omitempty"`
	// HiddenProviders are the found providers left out of the provider lists.
	HiddenProviders []string `json:"hidden_providers,omitempty"`
}

const maxProviderStoreBytes int64 = 2 << 20
const maxProtectedProviderStoreBytes int64 = 4 << 20

type persistedProvider struct {
	ID               string            `json:"id"`
	Type             string            `json:"type"`
	Name             string            `json:"name"`
	BaseURL          string            `json:"base_url,omitempty"`
	Model            string            `json:"model,omitempty"`
	MaxTokens        int               `json:"max_tokens,omitempty"`
	TimeoutSeconds   int               `json:"timeout_seconds,omitempty"`
	ProtectedSecrets string            `json:"protected_secrets,omitempty"`
	APIKey           string            `json:"api_key,omitempty"`       // legacy read only
	ExtraHeaders     map[string]string `json:"extra_headers,omitempty"` // legacy read only
}

// ProviderStoreKind names the provider store in the migration journal.
const ProviderStoreKind = "providers"

// providerStoreV2Version marks the open provider file of the new generation.
const providerStoreV2Version = 2

type persistedSettings struct {
	// Version is 2 in agent-providers.v2.json and absent in the 0.7 file.
	Version             int                 `json:"version,omitempty"`
	ResultReviewEnabled bool                `json:"result_review_enabled,omitempty"`
	AuthorName          string              `json:"author_name,omitempty"`
	Providers           []persistedProvider `json:"providers"`
	SmartMemoryEnabled  bool                `json:"smart_memory_enabled,omitempty"`
	SelfImprovement     bool                `json:"self_improvement,omitempty"`
	HiddenProviders     []string            `json:"hidden_providers,omitempty"`
}

type providerSecrets struct {
	APIKey       string            `json:"api_key,omitempty"`
	ExtraHeaders map[string]string `json:"extra_headers,omitempty"`
}

// Store loads and saves Settings with an exclusive lock.
type Store struct {
	path           string
	mu             sync.Mutex
	protectAllData bool
	// carryover holds provider entries whose secrets could not be decoded at
	// load time. They are re-emitted verbatim by every save so a DPAPI hiccup
	// or a corrupt entry can never be silently erased by the next write, and
	// one broken provider never hides the healthy ones.
	carryover []persistedProvider
	// quarantined holds why each carried entry could not be opened.
	quarantined []error
	// unreadable is why the whole store file could not be read at the last
	// load; it is kept unchanged and every save refuses meanwhile.
	unreadable error
	// corruptNoted throttles the corrupt-entry log to state changes: Load runs
	// on every provider resolution and must not spam.
	corruptNoted string
}

// newPath is the open provider file of the new generation.
func (s *Store) newPath() string { return securematerial.NewFilePath(s.path) }

// NewStore creates a store persisting at path (file may not exist yet).
func NewStore(path string) *Store { return &Store{path: path} }

// DefaultProviderStorePath locates the per-user provider store. It is never
// derived from the executable directory, which may be shared or writable by
// another machine/user.
func DefaultProviderStorePath() (string, error) {
	root, err := securematerial.DefaultDir()
	if err != nil {
		return "", fmt.Errorf("locate user config directory: %w", err)
	}
	return filepath.Join(root, "agent-providers.json"), nil
}

// OpenUserStore opens only the protected per-user destination. A provider file
// beside a portable executable is untrusted configuration authority: silently
// importing it from SMB could plant a credential destination/BaseURL before
// the first upgraded start. It is left untouched and named in the log.
func OpenUserStore(legacyPath, overridePath string) (*Store, error) {
	path := strings.TrimSpace(overridePath)
	if path == "" {
		var err error
		path, err = DefaultProviderStorePath()
		if err != nil {
			return nil, err
		}
	}
	store := NewStore(path)
	store.protectAllData = true
	if securematerial.PathsEqual(path, legacyPath) {
		return nil, fmt.Errorf("refusing executable-adjacent provider store; choose a protected per-user path and re-enter providers")
	}
	if _, err := os.Lstat(legacyPath); legacyPath != "" && err == nil {
		log.Printf("Security notice: ignored providers saved beside the program in %q; enter them again in the settings and delete that file, it holds their keys in plain text", legacyPath)
	}

	if err := ensurePrivateStoreDir(path); err != nil {
		return nil, err
	}
	settings, legacyFormat, err := store.loadWithFormat()
	switch {
	case err != nil:
		// Never fatal: Multidex starts, the providers that cannot
		// be read stay untouched, and every change refuses until they can be
		// read; the security status reports them.
		log.Printf("agent: the provider store cannot be read and is left unchanged: %v", err)
	case legacyFormat:
		if err := store.save(settings); err != nil {
			log.Printf("agent: could not protect the plaintext provider secrets yet: %v", err)
		} else if verified, _, err := store.loadWithFormat(); err != nil || !settingsEqual(settings, verified) {
			log.Printf("agent: could not verify the protected provider store")
		}
	}
	return store, nil
}

func settingsEqual(left, right Settings) bool {
	leftRaw, leftErr := json.Marshal(left)
	rightRaw, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftRaw) == string(rightRaw)
}

// Load returns the persisted settings, or empty defaults when the file is
// missing or unreadable.
func (s *Store) Load() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, _ := s.load()
	return out
}

func (s *Store) load() (Settings, error) {
	out, _, err := s.loadWithFormat()
	return out, err
}

func (s *Store) loadWithFormat() (Settings, bool, error) {
	var out Settings
	legacyFormat := false
	var data []byte
	var upgraded bool
	err := securematerial.AccessSecretFiles(ProviderStoreKind, func(current bool) error {
		var readErr error
		upgraded = current
		data, readErr = s.readStoreFile(current)
		return readErr
	})
	if securematerial.IsMissing(err) {
		s.carryover, s.quarantined, s.unreadable = nil, nil, nil
		out.Providers = []ProviderConfig{}
		return out, false, nil
	}
	if err != nil {
		s.unreadable = err
		return out, false, fmt.Errorf("the saved providers cannot be read here and are kept unchanged: %w", err)
	}
	var persisted persistedSettings
	if err := json.Unmarshal(data, &persisted); err != nil {
		s.unreadable = fmt.Errorf("parse provider settings: %w", err)
		return Settings{}, false, fmt.Errorf("the saved providers are damaged and kept unchanged: %w", err)
	}
	if s.protectAllData && upgraded && persisted.Version != providerStoreV2Version {
		s.unreadable = fmt.Errorf("unknown provider store version %d", persisted.Version)
		return Settings{}, false, fmt.Errorf("the saved providers have an unknown format and are kept unchanged")
	}
	s.unreadable = nil
	out.AuthorName = persisted.AuthorName
	out.ResultReviewEnabled = persisted.ResultReviewEnabled
	out.SmartMemoryEnabled = persisted.SmartMemoryEnabled
	out.SelfImprovement = persisted.SelfImprovement
	out.HiddenProviders = persisted.HiddenProviders
	out.Providers = make([]ProviderConfig, 0, len(persisted.Providers))
	var carry []persistedProvider
	var carryErrs []error
	var entryIssues []string
	quarantine := func(saved persistedProvider, err error) {
		// One undecodable entry must not hide the healthy providers or block
		// writes. The raw entry survives every save verbatim (carryover), so
		// nothing is silently erased and the computer or user whose key sealed
		// it, or a secrets transfer file, can still open it.
		carry = append(carry, saved)
		carryErrs = append(carryErrs, err)
		entryIssues = append(entryIssues, fmt.Sprintf("provider %q: %v", saved.ID, err))
	}
	for _, saved := range persisted.Providers {
		cfg := ProviderConfig{
			ID: saved.ID, Type: saved.Type, Name: saved.Name, BaseURL: saved.BaseURL,
			Model: saved.Model, MaxTokens: saved.MaxTokens, TimeoutSeconds: saved.TimeoutSeconds,
		}
		if saved.ProtectedSecrets != "" {
			if saved.APIKey != "" || saved.ExtraHeaders != nil {
				quarantine(saved, fmt.Errorf("mixes protected and plaintext secrets"))
				continue
			}
			plain, err := securematerial.Open(saved.ProtectedSecrets)
			if err != nil {
				quarantine(saved, err)
				continue
			}
			var secrets providerSecrets
			decoder := json.NewDecoder(strings.NewReader(string(plain)))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&secrets); err != nil {
				quarantine(saved, fmt.Errorf("protected secrets are corrupt: %w", err))
				continue
			}
			if err := decoder.Decode(&struct{}{}); err != io.EOF {
				quarantine(saved, fmt.Errorf("protected secrets contain multiple values"))
				continue
			}
			cfg.APIKey = secrets.APIKey
			cfg.ExtraHeaders = secrets.ExtraHeaders
		} else {
			// An early store without sealed secrets is rewritten by OpenUserStore.
			cfg.APIKey = saved.APIKey
			cfg.ExtraHeaders = saved.ExtraHeaders
			legacyFormat = legacyFormat || saved.APIKey != "" || saved.ExtraHeaders != nil
		}
		cfg = normalizeLoadedProvider(cfg)
		if err := ValidateExtraHeaders(cfg.ExtraHeaders); err != nil {
			quarantine(saved, err)
			continue
		}
		out.Providers = append(out.Providers, cfg)
	}
	if out.Providers == nil {
		out.Providers = []ProviderConfig{}
	}
	s.carryover, s.quarantined = carry, carryErrs
	issueKey := strings.Join(entryIssues, "; ")
	if issueKey != s.corruptNoted {
		if issueKey != "" {
			log.Printf("agent: provider store: %d entr%s quarantined, %d healthy kept: %s",
				len(carry), map[bool]string{true: "y", false: "ies"}[len(carry) == 1],
				len(out.Providers), issueKey)
		}
		s.corruptNoted = issueKey
	}
	return out, legacyFormat, nil
}

func (s *Store) save(v Settings) error {
	if s.unreadable != nil {
		return fmt.Errorf("the saved providers cannot be read here and are kept unchanged: %w", s.unreadable)
	}
	return securematerial.AccessSecretFiles(ProviderStoreKind, func(upgraded bool) error {
		return s.saveIn(v, upgraded)
	})
}

func (s *Store) saveIn(v Settings, upgraded bool) error {
	newGeneration := s.protectAllData && upgraded
	seal := securematerial.SealLegacy
	if newGeneration {
		seal = securematerial.SealValue
	}
	persisted := persistedSettings{AuthorName: v.AuthorName, Providers: make([]persistedProvider, 0, len(v.Providers)), SmartMemoryEnabled: v.SmartMemoryEnabled, SelfImprovement: v.SelfImprovement, ResultReviewEnabled: v.ResultReviewEnabled, HiddenProviders: v.HiddenProviders}
	if newGeneration {
		persisted.Version = providerStoreV2Version
	}
	for _, cfg := range v.Providers {
		saved := persistedProvider{
			ID: cfg.ID, Type: cfg.Type, Name: cfg.Name, BaseURL: cfg.BaseURL, Model: cfg.Model,
			MaxTokens: cfg.MaxTokens, TimeoutSeconds: cfg.TimeoutSeconds,
		}
		if cfg.APIKey != "" || cfg.ExtraHeaders != nil {
			plain, err := json.Marshal(providerSecrets{APIKey: cfg.APIKey, ExtraHeaders: cfg.ExtraHeaders})
			if err != nil {
				return fmt.Errorf("encode provider secrets: %w", err)
			}
			saved.ProtectedSecrets, err = seal(plain)
			if err != nil {
				return err
			}
		}
		persisted.Providers = append(persisted.Providers, saved)
	}
	// Quarantined entries ride along byte-identically: a save must never be
	// the event that erases a provider the machine merely failed to decrypt.
	kept := make(map[string]bool, len(persisted.Providers))
	for _, saved := range persisted.Providers {
		kept[saved.ID] = true
	}
	for _, saved := range s.carryover {
		if !kept[saved.ID] {
			persisted.Providers = append(persisted.Providers, saved)
		}
	}
	data, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		return err
	}
	if int64(len(data)) > maxProviderStoreBytes {
		return fmt.Errorf("provider settings exceed %d bytes", maxProviderStoreBytes)
	}
	switch {
	case newGeneration:
		return securematerial.AtomicWrite(s.newPath(), data, maxProviderStoreBytes)
	case s.protectAllData:
		return securematerial.WriteLegacy(s.path, data, maxProtectedProviderStoreBytes)
	}
	return securematerial.AtomicWrite(s.path, data, maxProviderStoreBytes)
}

func ensurePrivateStoreDir(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create provider config directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("restrict provider config directory: %w", err)
	}
	return nil
}

func readBoundedStoreFile(path string) ([]byte, error) {
	return securematerial.ReadBounded(path, maxProviderStoreBytes)
}

func (s *Store) readStoreFile(upgraded bool) ([]byte, error) {
	switch {
	case s.protectAllData && upgraded:
		return readBoundedStoreFile(s.newPath())
	case s.protectAllData:
		return securematerial.Read(s.path, maxProtectedProviderStoreBytes)
	}
	return readBoundedStoreFile(s.path)
}

// Upsert adds or updates a provider. A new provider gets a generated ID. An
// empty APIKey on update keeps the previously stored key, so the UI can edit
// a provider without ever echoing the secret back.
func (s *Store) Upsert(cfg ProviderConfig) (ProviderConfig, error) {
	cfg, err := normalizeProviderForSave(cfg)
	if err == nil {
		err = refuseAddressSecrets(cfg.BaseURL)
	}
	if err != nil {
		return cfg, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	set, err := s.load()
	if err != nil {
		return cfg, err
	}
	if cfg.ID == "" {
		cfg.ID = cfg.Type + "-" + randomID()
		set.Providers = append(set.Providers, cfg)
		return cfg, s.save(set)
	}
	for i, existing := range set.Providers {
		if existing.ID == cfg.ID {
			cfg.keepSecretsOf(existing)
			set.Providers[i] = cfg
			return cfg, s.save(set)
		}
	}
	// A provider whose secrets cannot be opened here (another computer or
	// user) stays in the file; entering its key again replaces the locked
	// value.
	for _, carried := range s.carryover {
		if carried.ID != cfg.ID {
			continue
		}
		if cfg.APIKey == "" && cfg.ExtraHeaders == nil {
			return cfg, fmt.Errorf("the key of provider %q cannot be opened here; enter it again", cfg.ID)
		}
		set.Providers = append(set.Providers, cfg)
		return cfg, s.save(set)
	}
	return cfg, fmt.Errorf("provider %q not found", cfg.ID)
}

// keepSecretsOf fills in the stored key and headers. They belong to the server
// they were entered for and go to no other.
func (cfg *ProviderConfig) keepSecretsOf(stored ProviderConfig) {
	if cfg.server() != stored.server() {
		return
	}
	if cfg.APIKey == "" {
		cfg.APIKey = stored.APIKey
	}
	if cfg.ExtraHeaders == nil {
		cfg.ExtraHeaders = stored.ExtraHeaders
	}
}

// server is the scheme, host and port of the address.
func (cfg ProviderConfig) server() string {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" && strings.EqualFold(strings.TrimSpace(cfg.Type), "anthropic") {
		base = anthropicDefaultBaseURL
	}
	address, err := url.Parse(base)
	if err != nil {
		return base
	}
	scheme, port := strings.ToLower(address.Scheme), address.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	return scheme + "://" + strings.ToLower(address.Hostname()) + ":" + port
}

// refuseAddressSecrets: the address is stored and shown openly.
func refuseAddressSecrets(base string) error {
	if address, err := url.Parse(strings.TrimSpace(base)); err == nil && address.User != nil {
		return fmt.Errorf("the address must not contain a user name or password; use the API key or an extra header")
	}
	return nil
}

// normalizeProviderForSave checks one provider the way every save does
// (Upsert and a secrets transfer): known type, a name, a base URL where the
// type needs one, bounded limits and valid headers.
func normalizeProviderForSave(cfg ProviderConfig) (ProviderConfig, error) {
	cfg.Type = strings.ToLower(strings.TrimSpace(cfg.Type))
	if isLegacyOllamaPreset(cfg) {
		cfg.Type = "ollama"
	}
	if cfg.Type == "ollama" {
		cfg.BaseURL = normalizeOllamaBaseURL(cfg.BaseURL)
	}
	if cfg.Type != "anthropic" && cfg.Type != "openai" && cfg.Type != "ollama" {
		return cfg, fmt.Errorf("unknown provider type %q", cfg.Type)
	}
	if strings.TrimSpace(cfg.Name) == "" {
		return cfg, fmt.Errorf("provider name is required")
	}
	if (cfg.Type == "openai" || cfg.Type == "ollama") && strings.TrimSpace(cfg.BaseURL) == "" {
		return cfg, fmt.Errorf("base_url is required for %s providers", cfg.Type)
	}
	if cfg.MaxTokens < 0 || cfg.MaxTokens > 1_000_000 {
		return cfg, fmt.Errorf("max_tokens must be between 1 and 1000000, or 0 for the provider default")
	}
	if cfg.TimeoutSeconds < 0 || (cfg.TimeoutSeconds > 0 && cfg.TimeoutSeconds < 60) || cfg.TimeoutSeconds > 4*60*60 {
		return cfg, fmt.Errorf("timeout_seconds must be between 60 and 14400, or 0 for no hard cap")
	}
	if cfg.ExtraHeaders != nil {
		if err := ValidateExtraHeaders(cfg.ExtraHeaders); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

// ValidateExtraHeaders is the single compiled validation boundary shared by
// the GUI API, TUI workspace and every direct Store caller. It applies Go's
// HTTP field-name grammar, excludes response-splitting controls, and bounds
// both per-field and aggregate persistence/request size.
func ValidateExtraHeaders(headers map[string]string) error {
	if len(headers) > 64 {
		return fmt.Errorf("extra headers are limited to 64 fields")
	}
	total := 0
	seen := make(map[string]string, len(headers))
	for name, value := range headers {
		total += len(name) + len(value)
		if name == "" || len(name) > 256 {
			return fmt.Errorf("invalid extra header name %q", name)
		}
		for _, char := range []byte(name) {
			if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' ||
				strings.ContainsRune("!#$%&'*+-.^_`|~", rune(char)) {
				continue
			}
			return fmt.Errorf("invalid extra header name %q", name)
		}
		canonical := strings.ToLower(name)
		if previous, ok := seen[canonical]; ok {
			return fmt.Errorf("extra header names %q and %q differ only by case", previous, name)
		}
		seen[canonical] = name
		if len(value) > 8192 {
			return fmt.Errorf("invalid value for extra header %q", name)
		}
		for _, char := range []byte(value) {
			if char == '\t' || char >= 0x20 && char != 0x7f {
				continue
			}
			return fmt.Errorf("invalid value for extra header %q", name)
		}
	}
	if total > 64*1024 {
		return fmt.Errorf("extra headers are too large")
	}
	return nil
}

// normalizeLoadedProvider upgrades only the unmistakable legacy preset that
// Multidex itself used to create. Arbitrary OpenAI-compatible configurations
// named after Ollama, including remote/reverse-proxied endpoints, remain on
// the generic protocol until the user explicitly selects native Ollama.
func normalizeLoadedProvider(cfg ProviderConfig) ProviderConfig {
	if isLegacyOllamaPreset(cfg) {
		cfg.Type = "ollama"
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Type), "ollama") {
		cfg.Type = "ollama"
		cfg.BaseURL = normalizeOllamaBaseURL(cfg.BaseURL)
	}
	return cfg
}

func isLegacyOllamaPreset(cfg ProviderConfig) bool {
	if !strings.EqualFold(strings.TrimSpace(cfg.Type), "openai") ||
		!strings.EqualFold(strings.TrimSpace(cfg.Name), "ollama") {
		return false
	}
	base := strings.ToLower(strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"))
	switch base {
	case "http://127.0.0.1:11434/v1", "http://localhost:11434/v1", "http://[::1]:11434/v1":
		return true
	default:
		return false
	}
}

// Delete removes a provider by ID.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	set, err := s.load()
	if err != nil {
		return err
	}
	out := set.Providers[:0]
	found := false
	for _, p := range set.Providers {
		if p.ID == id {
			found = true
			continue
		}
		out = append(out, p)
	}
	// A quarantined (undecodable) entry is invisible in the decoded set but
	// must still be deletable — otherwise the one entry that broke is the one
	// entry the user can never remove.
	carry := s.carryover[:0]
	for _, saved := range s.carryover {
		if saved.ID == id {
			found = true
			continue
		}
		carry = append(carry, saved)
	}
	s.carryover = carry
	if !found {
		return fmt.Errorf("provider %q not found", id)
	}
	set.Providers = out
	return s.save(set)
}

// Get returns a provider config by ID.
func (s *Store) Get(id string) (ProviderConfig, bool) {
	for _, p := range s.Load().Providers {
		if p.ID == id {
			return p, true
		}
	}
	return ProviderConfig{}, false
}

// SetAuthorName updates the publisher name used to sign generated apps.
func (s *Store) SetAuthorName(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	set, err := s.load()
	if err != nil {
		return err
	}
	set.AuthorName = strings.TrimSpace(name)
	return s.save(set)
}

// SmartMemoryEnabled preserves preference-read failures instead of treating a
// damaged protected document as an intentional OFF setting.
func (s *Store) SmartMemoryEnabled() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	return settings.SmartMemoryEnabled, err
}

// SetSmartMemoryEnabled persists the opt-in without changing provider routes.
func (s *Store) SetSmartMemoryEnabled(enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	if err != nil {
		return err
	}
	settings.SmartMemoryEnabled = enabled
	return s.save(settings)
}

func randomID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
