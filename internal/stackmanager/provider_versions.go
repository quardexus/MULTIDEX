// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"encoding/json"
	"maps"
	"sort"
	"strings"
)

func providerVersionKey(id, version string) string { return id + "@" + version }

// Historical descriptors are immutable. Updating the default adapter never
// rewrites saved project pins, runtime environments, defaults or leases.
func (m *Manager) providerVersionLocked(id, version string) (Provider, error) {
	p, err := m.providerLocked(id)
	if err == nil && (version == "" || p.Version == version) {
		return p, nil
	}
	if p, ok := m.state.ProviderVersions[providerVersionKey(id, version)]; ok {
		return p, nil
	}
	return Provider{}, &Failure{Code: "provider_unknown", Message: "The exact requested stack provider version is not registered."}
}

func (m *Manager) ProviderVersion(id, version string) (Provider, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.providerVersionLocked(id, version)
	if err != nil {
		return Provider{}, err
	}
	return cloneState(state{Providers: map[string]Provider{id: p}}).Providers[id], nil
}

func activateProviderVersion(next *state, p Provider, action, expected string, registry ...Provider) error {
	current, exists := next.Providers[p.ID]
	if exists && providerDescriptorEqual(current, p) {
		return nil
	}
	if action == "update_provider" {
		if !exists || expected == "" || current.Version != expected {
			return &Failure{Code: "provider_version_conflict", Message: "The current provider version differs; reload before updating."}
		}
		if !newerProviderVersion(p.Version, current.Version) {
			return &Failure{Code: "provider_version_conflict", Message: "A provider update requires a newer immutable version."}
		}
	} else if exists {
		return &Failure{Code: "provider_version_conflict", Message: "This provider already exists. Use stacks.update with expected_version to install a newer version."}
	}
	key := providerVersionKey(p.ID, p.Version)
	if prior, ok := next.ProviderVersions[key]; ok && !providerDescriptorEqual(prior, p) {
		return &Failure{Code: "provider_version_conflict", Message: "This exact provider version already has different bytes or metadata."}
	}
	// Validate the proposed graph before changing even the candidate maps.
	// Bootstrap declarations name provider IDs, so switching one active version
	// can otherwise make a retained older descriptor cyclic on the next Open.
	proposed := *next
	proposed.Providers = maps.Clone(next.Providers)
	proposed.ProviderVersions = maps.Clone(next.ProviderVersions)
	if proposed.Providers == nil {
		proposed.Providers = map[string]Provider{}
	}
	if proposed.ProviderVersions == nil {
		proposed.ProviderVersions = map[string]Provider{}
	}
	if exists {
		proposed.ProviderVersions[providerVersionKey(current.ID, current.Version)] = current
	}
	proposed.ProviderVersions[key] = p
	proposed.Providers[p.ID] = p
	if err := validateProviderVersionGraphs(proposed, registry); err != nil {
		return err
	}
	next.Providers, next.ProviderVersions = proposed.Providers, proposed.ProviderVersions
	return nil
}

func validateProviderVersionGraphs(proposed state, registry []Provider) error {
	active := map[string]Provider{}
	for _, provider := range registry {
		active[provider.ID] = provider
	}
	for id, provider := range proposed.Providers {
		active[id] = provider
	}
	graph := make([]Provider, 0, len(active))
	for _, provider := range active {
		graph = append(graph, provider)
	}
	versions := maps.Clone(proposed.ProviderVersions)
	if versions == nil {
		versions = map[string]Provider{}
	}
	for _, provider := range active {
		versions[providerVersionKey(provider.ID, provider.Version)] = provider
	}
	keys := make([]string, 0, len(versions))
	for key := range versions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := validateProviderBootstrap(versions[key], graph); err != nil {
			return &Failure{Code: "provider_version_conflict", Message: "The provider update would invalidate the retained bootstrap graph for " + key + ": " + err.Error()}
		}
	}
	return nil
}

func providerDescriptorEqual(a, b Provider) bool {
	a.AllowedActions, b.AllowedActions = nil, nil
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// Compare numeric core components without integer overflow; prerelease follows
// SemVer numeric-before-text ordering. Validation has already bounded syntax.
func newerProviderVersion(next, prior string) bool {
	core := func(s string) ([]string, string) { v, pre, _ := strings.Cut(s, "-"); return strings.Split(v, "."), pre }
	a, ap := core(next)
	b, bp := core(prior)
	if len(a) != 3 || len(b) != 3 {
		return false
	}
	cmpNumber := func(a, b string) int {
		a = strings.TrimLeft(a, "0")
		b = strings.TrimLeft(b, "0")
		if len(a) < len(b) {
			return -1
		}
		if len(a) > len(b) {
			return 1
		}
		return strings.Compare(a, b)
	}
	for i := range a {
		if c := cmpNumber(a[i], b[i]); c != 0 {
			return c > 0
		}
	}
	if ap == bp {
		return false
	}
	if ap == "" {
		return true
	}
	if bp == "" {
		return false
	}
	aa, bb := strings.Split(ap, "."), strings.Split(bp, ".")
	numeric := func(s string) bool {
		if s == "" {
			return false
		}
		for _, c := range s {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(aa) && i < len(bb); i++ {
		an, bn := numeric(aa[i]), numeric(bb[i])
		c := 0
		if an && bn {
			c = cmpNumber(aa[i], bb[i])
		} else if an != bn {
			if an {
				c = -1
			} else {
				c = 1
			}
		} else {
			c = strings.Compare(aa[i], bb[i])
		}
		if c != 0 {
			return c > 0
		}
	}
	return len(aa) > len(bb)
}
