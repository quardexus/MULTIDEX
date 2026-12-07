// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import "time"

// A verified acquirer result has crossed the owned-directory activation
// boundary. Complete the catalogue commit even if cancellation arrived just
// after that boundary: deleting shared cached files or claiming no side effects
// would both be wrong. Call only under m.mu after acquisition and validation;
// ordinary discovery/attachment still uses the cancellable commitLocked.
func (m *Manager) commitPreparedLocked(rec operationRecord, next state) error {
	unknown := func(message string, err error) error {
		if err != nil {
			message += ": " + err.Error()
		}
		return &Failure{Code: "acquisition_outcome_unknown", Message: message + ". Reconcile this operation and its exact prepared environment before retrying."}
	}
	if m.closed {
		return unknown("The host stopped after environment preparation", nil)
	}
	current, err := m.readOperationLocked(rec.View.ID)
	if err != nil {
		return unknown("The prepared environment's operation could not be read", err)
	}
	if current.View.State != "queued" && current.View.State != "running" && current.View.State != "cancelling" {
		return unknown("The prepared environment's operation is already terminal", nil)
	}
	current.View.State, current.View.Phase = "running", "activating"
	current.View.Cancellable = false
	current.View.UpdatedAt = time.Now().UTC()
	if err := m.writeOperationLocked(current); err != nil {
		return unknown("The prepared environment's activation receipt could not be saved", err)
	}
	if err := m.saveStateLocked(next); err != nil {
		return unknown("The prepared environment's catalogue commit could not be confirmed", err)
	}
	return nil
}
