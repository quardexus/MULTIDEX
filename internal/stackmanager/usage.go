// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import "fmt"

type successfulBuild struct {
	ProfileID     string `json:"profile_id"`
	SpecSHA256    string `json:"spec_sha256"`
	PackageSHA256 string `json:"package_sha256"`
}

// RecordSuccessfulBuild is called only after a signed candidate has been sealed.
// The idempotency key and increment are committed in the same durable write.
// Failures, drafts, user selections and retries never inflate the ranking.
func (m *Manager) RecordSuccessfulBuild(owner, callID string, spec BuildSpec, packageSHA256 string) error {
	if owner == "" || callID == "" || len(owner) > 256 || len(callID) > 256 || !sha256Pattern.MatchString(packageSHA256) {
		return &Failure{Code: "invalid_build_receipt", Message: "A stable owner, build ID and verified package digest are required."}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return fmt.Errorf("development environment manager is closed")
	}
	if _, _, err := m.profileLocked(spec); err != nil {
		return err
	}
	key := digestJSON([]string{owner, callID})
	receipt := successfulBuild{ProfileID: spec.ProfileID, SpecSHA256: digestJSON(spec), PackageSHA256: packageSHA256}
	if prior, exists := m.state.SuccessfulBuilds[key]; exists {
		if prior == receipt {
			return nil
		}
		return &Failure{Code: "build_receipt_conflict", Message: "This completed build ID already records another package or build specification."}
	}
	next := cloneState(m.state)
	if next.SuccessfulBuilds == nil {
		next.SuccessfulBuilds = map[string]successfulBuild{}
	}
	if next.Preferences.Usage[spec.ProfileID] == ^uint64(0) {
		return fmt.Errorf("profile usage counter is exhausted")
	}
	next.SuccessfulBuilds[key] = receipt
	next.Preferences.Usage[spec.ProfileID]++
	return m.saveStateLocked(next)
}
