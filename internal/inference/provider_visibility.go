// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"fmt"
	"regexp"
	"slices"
)

// Only providers that Multidex finds by itself can be left out of the list;
// a saved API provider is deleted instead.
var foundProviderID = regexp.MustCompile(`^(builtin|local|cli):[^\s\x00-\x1f\x7f][^\x00-\x1f\x7f]{0,199}$`)

const maxHiddenProviders = 256

// SetProviderShown puts a found provider into the provider lists or leaves it
// out, and returns everything that is left out now. It changes the lists only:
// a conversation that uses the provider goes on with it.
func (s *Store) SetProviderShown(id string, shown bool) ([]string, error) {
	if !foundProviderID.MatchString(id) {
		return nil, fmt.Errorf("id must name a built-in, local or CLI provider")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.load()
	if err != nil {
		return nil, err
	}
	hidden := slices.Clone(settings.HiddenProviders)
	at := slices.Index(hidden, id)
	switch {
	case shown && at >= 0:
		hidden = slices.Delete(hidden, at, at+1)
	case !shown && at < 0:
		if len(hidden) >= maxHiddenProviders {
			return nil, fmt.Errorf("too many providers are left out of the list")
		}
		hidden = append(hidden, id)
	default:
		return hidden, nil
	}
	settings.HiddenProviders = hidden
	return hidden, s.save(settings)
}
