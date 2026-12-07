// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

// The provider side of "Transfer secrets" and "Forget unavailable secrets".
// The transfer file itself is built and
// read by the API; the store only hands out the providers it can open and
// takes back the providers of a file, re-sealed with this computer's data key.

// transferProviderID bounds the provider ids a transfer file may carry: ids
// this store generates are "<type>-<8 hex>", older stores used other safe ids.
var transferProviderID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// MaxTransferProviders bounds the providers of one transfer file.
const MaxTransferProviders = 256

// TransferableProviders returns the providers whose secrets can be opened
// here and that carry a key or headers, in the store's order, and how many
// providers are kept locked (their secrets cannot travel). An unreadable
// store is an error: nothing of it can be transferred.
func (s *Store) TransferableProviders() ([]ProviderConfig, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	if err != nil {
		return nil, 0, err
	}
	out := make([]ProviderConfig, 0, len(settings.Providers))
	for _, provider := range settings.Providers {
		if provider.APIKey == "" && len(provider.ExtraHeaders) == 0 {
			continue
		}
		copied := provider
		if provider.ExtraHeaders != nil {
			copied.ExtraHeaders = make(map[string]string, len(provider.ExtraHeaders))
			for name, value := range provider.ExtraHeaders {
				copied.ExtraHeaders[name] = value
			}
		}
		out = append(out, copied)
	}
	return out, len(s.carryover), nil
}

// ProviderImport says what a transfer did with each provider of the file.
type ProviderImport struct {
	// Replaced: a provider kept here with a key that cannot be opened took
	// the key of the file (with its configuration, which travelled with it).
	Replaced []string `json:"replaced"`
	// Added: providers this store did not have.
	Added []string `json:"added"`
	// Kept: providers this store can already open; the file never overwrites
	// what was entered here.
	Kept []string `json:"kept"`
}

// Changed reports whether the import wrote anything.
func (p ProviderImport) Changed() bool { return len(p.Replaced)+len(p.Added) > 0 }

// ValidateTransferProviders checks the providers of a transfer file before
// anything is written: ids, types, limits, headers, and one entry per id.
func ValidateTransferProviders(providers []ProviderConfig) ([]ProviderConfig, error) {
	if len(providers) > MaxTransferProviders {
		return nil, fmt.Errorf("a transfer file carries at most %d providers", MaxTransferProviders)
	}
	seen := make(map[string]bool, len(providers))
	out := make([]ProviderConfig, 0, len(providers))
	for i, provider := range providers {
		if !transferProviderID.MatchString(provider.ID) {
			return nil, fmt.Errorf("provider %d has an invalid id", i+1)
		}
		if seen[provider.ID] {
			return nil, fmt.Errorf("provider %q appears twice", provider.ID)
		}
		seen[provider.ID] = true
		if provider.APIKey == "" && len(provider.ExtraHeaders) == 0 {
			return nil, fmt.Errorf("provider %q carries no secret", provider.ID)
		}
		normalized, err := normalizeProviderForSave(provider)
		if err != nil {
			return nil, fmt.Errorf("provider %q: %w", provider.ID, err)
		}
		out = append(out, normalized)
	}
	return out, nil
}

// ImportProviders adds the providers of a transfer file in one save: a
// provider kept here whose secrets cannot be opened is replaced by the one of
// the same id, a provider this store does not have is added, and a provider
// this store can open is kept as it is. A store that cannot be read refuses
// the whole import and stays unchanged.
func (s *Store) ImportProviders(providers []ProviderConfig) (ProviderImport, error) {
	result := ProviderImport{Replaced: []string{}, Added: []string{}, Kept: []string{}}
	validated, err := ValidateTransferProviders(providers)
	if err != nil {
		return result, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set, err := s.load()
	if err != nil {
		return result, err
	}
	readable := make(map[string]bool, len(set.Providers))
	for _, provider := range set.Providers {
		readable[provider.ID] = true
	}
	locked := make(map[string]bool, len(s.carryover))
	for _, carried := range s.carryover {
		locked[carried.ID] = true
	}
	for _, provider := range validated {
		switch {
		case readable[provider.ID]:
			result.Kept = append(result.Kept, provider.ID)
		case locked[provider.ID]:
			// save() drops the carried entry of the same id.
			set.Providers = append(set.Providers, provider)
			result.Replaced = append(result.Replaced, provider.ID)
		default:
			set.Providers = append(set.Providers, provider)
			result.Added = append(result.Added, provider.ID)
		}
	}
	if !result.Changed() {
		return result, nil
	}
	if err := s.save(set); err != nil {
		return ProviderImport{Replaced: []string{}, Added: []string{}, Kept: []string{}}, err
	}
	return result, nil
}

// ForgottenProviders says what ForgetUnavailable did.
type ForgottenProviders struct {
	// Providers counts the provider entries taken out of the store.
	Providers int `json:"providers"`
	// Files lists the whole files kept aside (their providers are unknown).
	Files []string `json:"files,omitempty"`
}

// Forgettable reports a value that "Forget unavailable secrets" may drop:
// its data key is not on this computer or for this user, or it is damaged. A
// value that is locked only because the key store is unavailable now is never
// forgettable: it opens again once the key store does.
func Forgettable(err error) bool {
	if err == nil {
		return false
	}
	if securematerial.IsLocked(err) {
		return securematerial.IsKeyMissing(err)
	}
	return true
}

// ForgetUnavailable stops keeping the provider secrets that cannot be opened
// here: entries whose key is missing or that are damaged leave the
// store, their exact bytes kept aside in a side file next to it; a whole
// provider file that cannot be opened is moved aside. Providers that open are
// never touched, and nothing is forgotten while the key store is only
// unavailable.
func (s *Store) ForgetUnavailable() (ForgottenProviders, error) {
	result := ForgottenProviders{}
	s.mu.Lock()
	defer s.mu.Unlock()
	set, err := s.load()
	upgraded := securematerial.KindUpgraded(ProviderStoreKind) && s.protectAllData
	current := s.path
	if upgraded {
		current = s.newPath()
	}
	if err != nil {
		if !Forgettable(s.unreadable) {
			return result, err
		}
		moved, moveErr := securematerial.MoveAside(current)
		if moveErr != nil {
			return result, fmt.Errorf("keep the unreadable provider file aside: %w", moveErr)
		}
		log.Printf("agent: forgot the provider file that cannot be opened here; it is kept as %s", filepath.Base(moved))
		result.Files = append(result.Files, filepath.Base(moved))
		s.carryover, s.quarantined, s.unreadable = nil, nil, nil
	} else {
		var forget, keep []persistedProvider
		var keepErrs []error
		for i, carried := range s.carryover {
			var cause error
			if i < len(s.quarantined) {
				cause = s.quarantined[i]
			}
			if Forgettable(cause) {
				forget = append(forget, carried)
				continue
			}
			keep = append(keep, carried)
			keepErrs = append(keepErrs, cause)
		}
		if len(forget) > 0 {
			side, err := keepForgottenProviders(current, forget)
			if err != nil {
				return result, err
			}
			previous, previousErrs := s.carryover, s.quarantined
			s.carryover, s.quarantined = keep, keepErrs
			if err := s.save(set); err != nil {
				s.carryover, s.quarantined = previous, previousErrs
				_ = os.Remove(side)
				return result, err
			}
			log.Printf("agent: forgot %d provider key(s) that cannot be opened here; their entries are kept in %s", len(forget), filepath.Base(side))
			result.Providers = len(forget)
		}
	}
	// After the migration an old provider file that could not be opened stays
	// next to the new one (the rollback cushion); it is of no use here.
	if upgraded {
		if _, err := securematerial.Read(s.path, maxProtectedProviderStoreBytes); err != nil && !securematerial.IsMissing(err) && Forgettable(err) {
			moved, moveErr := securematerial.MoveAside(s.path)
			if moveErr != nil {
				return result, fmt.Errorf("keep the old provider file aside: %w", moveErr)
			}
			log.Printf("agent: forgot the old provider file that cannot be opened here; it is kept as %s", filepath.Base(moved))
			result.Files = append(result.Files, filepath.Base(moved))
		}
	}
	return result, nil
}

// SupersedeUnreadableOldFile moves aside the old provider file of the
// migration when it cannot be opened on this computer (its key is missing)
// after a transfer file brought the providers of the other computer. It
// reports the name it was kept as, or "" when there was nothing to do.
func (s *Store) SupersedeUnreadableOldFile() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !securematerial.KindUpgraded(ProviderStoreKind) || !s.protectAllData {
		return "", nil
	}
	_, err := securematerial.Read(s.path, maxProtectedProviderStoreBytes)
	if err == nil || securematerial.IsMissing(err) || !securematerial.IsAnotherComputer(err) {
		return "", nil
	}
	moved, err := securematerial.MoveAside(s.path)
	if err != nil {
		return "", err
	}
	log.Printf("agent: the old provider file sealed on another computer was replaced by a secrets transfer; it is kept as %s", filepath.Base(moved))
	return filepath.Base(moved), nil
}

// keepForgottenProviders writes the exact entries being forgotten to a side
// file next to the store (never over an existing one) and returns its path.
func keepForgottenProviders(storePath string, entries []persistedProvider) (string, error) {
	raw, err := json.MarshalIndent(struct {
		Format    string              `json:"format"`
		Forgotten string              `json:"forgotten_at"`
		Providers []persistedProvider `json:"providers"`
	}{Format: "multidex-forgotten-providers-v1", Forgotten: time.Now().UTC().Format(time.RFC3339), Providers: entries}, "", "  ")
	if err != nil {
		return "", err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for attempt := 0; attempt < 100; attempt++ {
		side := storePath + ".forgotten-" + stamp
		if attempt > 0 {
			side = fmt.Sprintf("%s-%d", side, attempt)
		}
		if _, err := os.Lstat(side); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err := securematerial.AtomicWrite(side, append(raw, '\n'), maxProviderStoreBytes); err != nil {
			return "", fmt.Errorf("keep the forgotten providers aside: %w", err)
		}
		return side, nil
	}
	return "", errors.New("no free name to keep the forgotten providers aside")
}

// TransferKeyCount reports how many provider keys a transfer file made now
// would carry (0 while the store cannot be read).
func (s *Store) TransferKeyCount() int {
	providers, _, err := s.TransferableProviders()
	if err != nil {
		return 0
	}
	return len(providers)
}
