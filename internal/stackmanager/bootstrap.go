// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

type bootstrapContextKey struct{}
type bootstrapSnapshot struct {
	provider     string
	environments []Environment
}

// This callback never starts work. All dependencies have already completed
// their durable operations before their parent takes a worker slot.
func preparedBootstrap(ctx context.Context, provider Provider) ([]Environment, error) {
	snapshot, ok := ctx.Value(bootstrapContextKey{}).(bootstrapSnapshot)
	if !ok || snapshot.provider != provider.ID || len(snapshot.environments) != len(provider.Bootstrap) {
		return nil, &Failure{Code: "bootstrap_required", Message: "Bootstrap preparation has not completed for this operation."}
	}
	result := make([]Environment, len(snapshot.environments))
	for i, e := range snapshot.environments {
		if e.ProviderID != provider.Bootstrap[i] {
			return nil, &Failure{Code: "bootstrap_required", Message: "Bootstrap preparation differs from the registered provider."}
		}
		if err := verifyEnvironment(ctx, e); err != nil {
			return nil, err
		}
		result[i] = cloneEnvironment(e)
	}
	return result, nil
}

func bootstrapRequestID(parent, provider string) string {
	sum := sha256.Sum256([]byte(parent + "\x00" + provider))
	return "bootstrap-" + hex.EncodeToString(sum[:])
}

func (m *Manager) recordBootstrap(id, child string, environments []Environment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.readOperationLocked(id)
	if err != nil {
		return err
	}
	if rec.View.State == "cancelling" {
		return context.Canceled
	}
	if child != "" {
		found := false
		for _, existing := range rec.View.Children {
			found = found || existing == child
		}
		if !found {
			rec.View.Children = append(rec.View.Children, child)
		}
	}
	if environments != nil {
		rec.View.Bootstrap = make([]Environment, len(environments))
		for i, e := range environments {
			rec.View.Bootstrap[i] = cloneEnvironment(e)
		}
	}
	rec.View.Phase = "bootstrap"
	rec.View.State = "running"
	rec.View.UpdatedAt = time.Now().UTC()
	return m.writeOperationLocked(rec)
}

func (m *Manager) awaitBootstrap(ctx context.Context, owner string, op Operation) (Environment, error) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		switch op.State {
		case "completed":
			if op.Result == nil {
				return Environment{}, &Failure{Code: "bootstrap_unavailable", Message: "Bootstrap operation completed without a verified environment."}
			}
			return m.ResolveByID(ctx, op.Result.ID)
		case "unknown":
			return Environment{}, &Failure{Code: "outcome_unknown", Message: "Bootstrap operation has an unknown outcome; reconcile " + op.ID + " before requesting new preparation."}
		case "failed", "cancelled":
			if op.Error != nil {
				return Environment{}, op.Error
			}
			return Environment{}, &Failure{Code: "bootstrap_unavailable", Message: "Bootstrap operation did not complete: " + op.ID}
		}
		select {
		case <-ctx.Done():
			cancelled, err := m.Cancel(owner, op.ID)
			if err != nil || cancelled.State == "unknown" {
				return Environment{}, &Failure{Code: "outcome_unknown", Message: "Bootstrap cancellation could not be confirmed: " + op.ID}
			}
			return Environment{}, ctx.Err()
		case <-ticker.C:
			var err error
			op, err = m.Operation(owner, op.ID)
			if err != nil {
				return Environment{}, err
			}
		}
	}
}

func (m *Manager) prepareBootstrap(ctx context.Context, rec operationRecord) (context.Context, func() error, error) {
	leases := []string{}
	cleanup := func() error {
		var result error
		for _, id := range leases {
			result = errors.Join(result, m.Release(rec.Owner, id))
		}
		return result
	}
	if rec.Request.Action != "prepare" {
		return ctx, cleanup, nil
	}
	p, err := m.ProviderVersion(rec.Request.ProviderID, rec.Request.ProviderVersion)
	if err != nil {
		return ctx, cleanup, err
	}
	if len(p.Bootstrap) == 0 {
		return ctx, cleanup, nil
	}
	// Admission must precede child mutations, not merely the parent's Acquire.
	if m.options.Acquirer == nil {
		return ctx, cleanup, &Failure{Code: "preparation_unavailable", Message: "Automatic preparation is unavailable."}
	}
	if action := m.options.Acquirer.Availability(p, m.options.Host); !action.Allowed {
		return ctx, cleanup, &Failure{Code: action.ReasonCode, Message: action.Message}
	}
	snapshot := bootstrapSnapshot{provider: p.ID, environments: []Environment{}}
	for _, id := range p.Bootstrap {
		if err := ctx.Err(); err != nil {
			return ctx, cleanup, err
		}
		requestID := bootstrapRequestID(rec.View.ID, id)
		op, previousErr := m.RequestOperation(rec.Owner, requestID)
		var environment Environment
		if previousErr == nil {
			// An unknown prior child is never bypassed by a newly visible file.
			environment, err = m.awaitBootstrap(ctx, rec.Owner, op)
		} else {
			var failure *Failure
			if !errors.As(previousErr, &failure) || failure.Code != "operation_unknown" {
				return ctx, cleanup, previousErr
			}
			environment, err = m.Resolve(ctx, id, "")
			if err != nil && ctx.Err() == nil {
				childID := operationID(rec.Owner, requestID)
				if err = m.recordBootstrap(rec.View.ID, childID, nil); err != nil {
					return ctx, cleanup, err
				}
				op, err = m.Start(ctx, rec.Owner, Request{RequestID: requestID, Action: "prepare", ProviderID: id, Origin: rec.Request.Origin, Project: rec.Request.Project})
				if err == nil {
					environment, err = m.awaitBootstrap(ctx, rec.Owner, op)
				}
			}
		}
		if err != nil {
			return ctx, cleanup, err
		}
		lease := bootstrapRequestID(rec.View.ID, "lease:"+id)
		// Include the lease in cleanup before Pin: its durable outcome may be unknown.
		leases = append(leases, lease)
		environment, err = m.Pin(rec.Owner, lease, environment.ID)
		if err != nil {
			return ctx, cleanup, err
		}
		if err = verifyEnvironment(ctx, environment); err != nil {
			return ctx, cleanup, err
		}
		snapshot.environments = append(snapshot.environments, environment)
		if err = m.recordBootstrap(rec.View.ID, "", snapshot.environments); err != nil {
			return ctx, cleanup, err
		}
	}
	return context.WithValue(ctx, bootstrapContextKey{}, snapshot), cleanup, nil
}
