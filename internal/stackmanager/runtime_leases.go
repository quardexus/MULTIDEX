// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
)

// RetainRuntimeEnvironments atomically protects every selected runtime from
// removal. During replacement retainExisting keeps the previous installation's
// runtimes pinned until activation or rollback has a confirmed outcome.
func (m *Manager) RetainRuntimeEnvironments(owner string, ids []string, retainExisting bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner == "" || len(owner) > 256 || len(ids) > 64 {
		return &Failure{Code: "invalid_lease", Message: "A bounded runtime owner and environment set are required."}
	}
	next := cloneState(m.state)
	if !retainExisting {
		for id, lease := range next.Leases {
			if lease.Owner == owner {
				delete(next.Leases, id)
			}
		}
	}
	for _, id := range ids {
		environment, ok := next.Environments[id]
		if ok && environment.Source == "composite" {
			id = environment.BaseEnvironmentID
			environment, ok = next.Environments[id]
		}
		if !ok || !runtimeEnvironmentEligible(environment) {
			return &Failure{Code: "environment_unavailable", Message: "A required application runtime is unavailable."}
		}
		sum := sha256.Sum256([]byte(owner + "\x00" + id))
		leaseID := "runtime-" + hex.EncodeToString(sum[:])
		next.Leases[leaseID] = Lease{ID: leaseID, Owner: owner, EnvironmentID: id}
	}
	return m.saveStateLocked(next)
}

func (m *Manager) RuntimeEnvironments(owner string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := []string{}
	for _, lease := range m.state.Leases {
		if lease.Owner == owner {
			ids = append(ids, lease.EnvironmentID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}
