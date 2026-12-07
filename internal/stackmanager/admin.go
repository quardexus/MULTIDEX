// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"encoding/json"

	"github.com/quardexus/multidex/internal/securematerial"
)

// These methods are administrative projections only. They are intentionally
// separate from owner-scoped tools and must never be wired to module/MCP calls.
func (m *Manager) AdminOperation(id string) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.readOperationLocked(id)
	if err != nil {
		return Operation{}, &Failure{Code: "operation_unknown", Message: "Unknown environment operation."}
	}
	return m.observedOperationLocked(rec), nil
}
func (m *Manager) AdminCancel(id string) (Operation, error) {
	m.mu.Lock()
	rec, err := m.readOperationLocked(id)
	m.mu.Unlock()
	if err != nil {
		return Operation{}, &Failure{Code: "operation_unknown", Message: "Unknown environment operation."}
	}
	return m.Cancel(rec.Owner, id)
}
func (m *Manager) adminPlanOwner(ref string) (string, error) {
	file, err := m.planPath(ref)
	if err != nil {
		return "", err
	}
	raw, err := securematerial.ReadBounded(file, operationLimit)
	if err != nil {
		return "", &Failure{Code: "plan_unknown", Message: "Unknown build plan."}
	}
	var rec planRecord
	if json.Unmarshal(raw, &rec) != nil || rec.Owner == "" {
		return "", &Failure{Code: "plan_unknown", Message: "Unknown build plan."}
	}
	return rec.Owner, nil
}
func (m *Manager) AdminPlanStatus(ref string) (PlanView, error) {
	owner, err := m.adminPlanOwner(ref)
	if err != nil {
		return PlanView{}, err
	}
	return m.PlanStatus(owner, ref)
}
func (m *Manager) AdminConfigure(ctx context.Context, request ConfigureRequest) (PlanView, error) {
	owner, err := m.adminPlanOwner(request.PlanRef)
	if err != nil {
		return PlanView{}, err
	}
	return m.Configure(ctx, owner, request)
}
