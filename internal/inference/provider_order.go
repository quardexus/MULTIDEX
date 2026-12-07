// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"errors"
	"fmt"
	"slices"
)

// ErrProviderOrderChanged rejects a stale drag instead of undoing another
// window's reorder or dropping a provider added since the list was rendered.
var ErrProviderOrderChanged = errors.New("provider list changed; reload it before reordering")

// ReorderProviders changes only presentation order. Credentials, configuration
// and memory preferences remain in the same locked, protected store transaction.
func (s *Store) ReorderProviders(ids, expected []string) error {
	if ids == nil || expected == nil {
		return fmt.Errorf("ids and expected_ids are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	if err != nil {
		return err
	}
	current := make([]string, len(settings.Providers))
	byID := make(map[string]ProviderConfig, len(current))
	for i, provider := range settings.Providers {
		current[i] = provider.ID
		byID[provider.ID] = provider
	}
	if !slices.Equal(current, expected) {
		return ErrProviderOrderChanged
	}
	if len(ids) != len(current) {
		return fmt.Errorf("ids must contain every configured provider exactly once")
	}
	ordered := make([]ProviderConfig, 0, len(ids))
	for _, id := range ids {
		provider, exists := byID[id]
		if !exists {
			return fmt.Errorf("ids must contain every configured provider exactly once")
		}
		ordered = append(ordered, provider)
		delete(byID, id)
	}
	if slices.Equal(ids, current) {
		return nil
	}
	settings.Providers = ordered
	return s.save(settings)
}
