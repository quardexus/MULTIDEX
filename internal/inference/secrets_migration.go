// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/quardexus/multidex/internal/securematerial"
)

// ProviderStoreMigration is the migration step of the provider store: it
// writes agent-providers.v2.json, open
// outside and every secret sealed with the data key, from the sealed 0.7 file,
// verifies it and leaves the 0.7 file untouched. Values that cannot be opened
// here ride along unchanged.
func ProviderStoreMigration(oldPath string) securematerial.MigrationStep {
	return securematerial.MigrationStep{
		Kind:    ProviderStoreKind,
		OldPath: oldPath,
		Convert: func(oldRaw []byte) (securematerial.MigrationOutcome, error) {
			return convertProviderStore(securematerial.NewFilePath(oldPath), oldRaw)
		},
	}
}

func convertProviderStore(newPath string, oldRaw []byte) (securematerial.MigrationOutcome, error) {
	plain, err := securematerial.OpenEnvelope(oldRaw)
	if err != nil {
		if securematerial.IsLocked(err) || securematerial.IsCorrupt(err) {
			// The whole file cannot be opened here (another computer or user,
			// or damage): it stays as it is and the status reports it.
			return securematerial.OutcomeKept, nil
		}
		return "", err
	}
	var persisted persistedSettings
	if err := json.Unmarshal(plain, &persisted); err != nil {
		return securematerial.OutcomeKept, nil
	}
	opened := make([][]byte, len(persisted.Providers))
	for i := range persisted.Providers {
		provider := &persisted.Providers[i]
		if provider.ProtectedSecrets == "" && (provider.APIKey != "" || provider.ExtraHeaders != nil) {
			// Plaintext secrets of an old executable-adjacent store.
			secrets, err := json.Marshal(providerSecrets{APIKey: provider.APIKey, ExtraHeaders: provider.ExtraHeaders})
			if err != nil {
				return "", err
			}
			provider.APIKey, provider.ExtraHeaders = "", nil
			provider.ProtectedSecrets = string(secrets) // sealed below
			opened[i] = secrets
		} else if provider.ProtectedSecrets != "" {
			value, err := securematerial.Open(provider.ProtectedSecrets)
			if err != nil {
				continue // carried unchanged
			}
			opened[i] = value
		}
		if opened[i] != nil {
			sealed, err := securematerial.SealValue(opened[i])
			if err != nil {
				// No usable data key now: the migration runs again later.
				return "", fmt.Errorf("seal provider %q: %w", provider.ID, err)
			}
			provider.ProtectedSecrets = sealed
		}
	}
	persisted.Version = providerStoreV2Version
	data, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		return "", err
	}
	if int64(len(data)) > maxProviderStoreBytes {
		return "", fmt.Errorf("provider settings exceed %d bytes", maxProviderStoreBytes)
	}
	if err := securematerial.AtomicWrite(newPath, data, maxProviderStoreBytes); err != nil {
		return "", err
	}
	// Read the new file back: every opened value must open to the same bytes,
	// every carried value must be unchanged.
	raw, err := securematerial.ReadBounded(newPath, maxProviderStoreBytes)
	if err != nil {
		return "", fmt.Errorf("read back %s: %w", filepath.Base(newPath), err)
	}
	var verified persistedSettings
	if err := json.Unmarshal(raw, &verified); err != nil || verified.Version != providerStoreV2Version || len(verified.Providers) != len(persisted.Providers) {
		return "", errors.New("the new provider file does not read back")
	}
	for i, provider := range verified.Providers {
		if provider.ID != persisted.Providers[i].ID || provider.ProtectedSecrets != persisted.Providers[i].ProtectedSecrets {
			return "", fmt.Errorf("provider %q does not read back", provider.ID)
		}
		if opened[i] == nil {
			continue
		}
		value, err := securematerial.Open(provider.ProtectedSecrets)
		if err != nil || !bytes.Equal(value, opened[i]) {
			return "", fmt.Errorf("the secrets of provider %q do not read back", provider.ID)
		}
	}
	return securematerial.OutcomeConverted, nil
}

// Path is the 0.7 file of the store; the new-generation file lives next to it.
func (s *Store) Path() string { return s.path }

// LockedProvider is a provider kept in the file whose secrets cannot be
// opened here; Upsert with its id and a new key replaces them.
type LockedProvider struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	BaseURL string `json:"base_url,omitempty"`
	Model   string `json:"model,omitempty"`
	// Reason is "key_missing" (sealed on another computer or for another
	// user), "locked" (the key store is unavailable now) or "damaged".
	Reason string `json:"reason"`
}

// LockedProviders lists the providers whose secrets cannot be opened here.
func (s *Store) LockedProviders() []LockedProvider {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, _ = s.loadWithFormat()
	out := make([]LockedProvider, 0, len(s.carryover))
	for i, carried := range s.carryover {
		reason := "damaged"
		if i < len(s.quarantined) {
			switch err := s.quarantined[i]; {
			case securematerial.IsKeyMissing(err):
				reason = "key_missing"
			case securematerial.IsLocked(err):
				reason = "locked"
			}
		}
		out = append(out, LockedProvider{ID: carried.ID, Type: carried.Type, Name: carried.Name, BaseURL: carried.BaseURL, Model: carried.Model, Reason: reason})
	}
	return out
}

// LockedSecrets reports the provider secrets that cannot be opened here, for
// the security status. It reads the store as Load does.
func (s *Store) LockedSecrets() securematerial.LockedSecrets {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, _ = s.loadWithFormat()
	report := securematerial.LockedSecrets{Kind: ProviderStoreKind}
	upgraded := securematerial.KindUpgraded(ProviderStoreKind)
	report.File = filepath.Base(s.path)
	if upgraded && s.protectAllData {
		report.File = filepath.Base(s.newPath())
	}
	if s.unreadable != nil {
		report.WholeFile = true
		report.Count(s.unreadable)
		return report
	}
	for _, err := range s.quarantined {
		report.Count(err)
	}
	// After the migration an old file that could not be opened here stays
	// next to the new one; its providers are unknown and locked.
	if upgraded && s.protectAllData && report.Empty() {
		if _, err := securematerial.Read(s.path, maxProtectedProviderStoreBytes); err != nil && !securematerial.IsMissing(err) {
			report.WholeFile = true
			report.File = filepath.Base(s.path)
			report.Count(err)
		}
	}
	return report
}
