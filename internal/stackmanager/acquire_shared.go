// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"errors"
	"path/filepath"
	"time"
)

type acquisitionFlight struct {
	done        chan struct{}
	cancel      context.CancelFunc
	waiters     map[uint64]func(string, Progress)
	environment Environment
	err         error
	stopping    bool
}

// Acquire shares one preparation among identical requests. Each caller retains
// its own cancellation: only the last departing waiter cancels the underlying
// download. Results are cloned so no caller can mutate another's SDK evidence.
func (a *ManagedAcquirer) Acquire(ctx context.Context, p Provider, version, root string, progress func(string, Progress)) (Environment, error) {
	if err := ctx.Err(); err != nil {
		return Environment{}, err
	}
	if len(p.Bootstrap) > 0 {
		if _, err := preparedBootstrap(ctx, p); err != nil {
			return Environment{}, err
		}
	}
	key := digestJSON([]string{filepath.Clean(root), acquisitionCacheKey(ctx, p, version, a.host)})
	a.flightMu.Lock()
	if a.flights == nil {
		a.flights = map[string]*acquisitionFlight{}
	}
	flight := a.flights[key]
	if flight != nil && flight.stopping {
		a.flightMu.Unlock()
		return Environment{}, &Failure{Code: "acquisition_outcome_unknown", Message: "A previous preparation is still acknowledging cancellation. Reconcile that operation before another preparation."}
	}
	start := flight == nil
	if start {
		shared, cancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &acquisitionFlight{done: make(chan struct{}), cancel: cancel, waiters: map[uint64]func(string, Progress){}}
		a.flights[key] = flight
		// The closure is launched under the lock; it cannot publish until unlock.
		go func() {
			environment, err := a.acquireOne(shared, p, version, root, func(phase string, value Progress) {
				a.flightMu.Lock()
				callbacks := make([]func(string, Progress), 0, len(flight.waiters))
				for _, callback := range flight.waiters {
					if callback != nil {
						callbacks = append(callbacks, callback)
					}
				}
				a.flightMu.Unlock()
				for _, callback := range callbacks {
					callback(phase, value)
				}
			})
			cancel()
			a.flightMu.Lock()
			flight.environment, flight.err = environment, err
			if a.flights[key] == flight {
				delete(a.flights, key)
			}
			close(flight.done)
			a.flightMu.Unlock()
		}()
	}
	a.nextWaiter++
	id := a.nextWaiter
	flight.waiters[id] = func(phase string, value Progress) {
		if progress != nil && ctx.Err() == nil {
			progress(phase, value)
		}
	}
	a.flightMu.Unlock()
	select {
	case <-flight.done:
		return cloneEnvironment(flight.environment), flight.err
	case <-ctx.Done():
		a.flightMu.Lock()
		delete(flight.waiters, id)
		last := len(flight.waiters) == 0
		if last {
			flight.stopping = true
			flight.cancel()
		}
		a.flightMu.Unlock()
		if last {
			// Do not claim cancellation while owned staging cleanup is unobserved.
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			select {
			case <-flight.done:
				// Completion can win the cancellation race after atomic activation.
				if flight.err == nil {
					return cloneEnvironment(flight.environment), nil
				}
				// Preserve the caller's deadline/cancellation cause when the
				// shared flight stopped only because we cancelled it, while
				// retaining any structured cleanup/unknown failure.
				if errors.Is(flight.err, context.Canceled) && ctx.Err() != nil && !errors.Is(flight.err, ctx.Err()) {
					var failure *Failure
					if errors.As(flight.err, &failure) {
						return Environment{}, errors.Join(ctx.Err(), flight.err)
					}
					return Environment{}, ctx.Err()
				}
				return Environment{}, flight.err
			case <-timer.C:
				return Environment{}, &Failure{Code: "acquisition_outcome_unknown", Message: "Preparation was cancelled but cleanup is not yet acknowledged. Reconcile the same operation before retrying."}
			}
		}
		return Environment{}, ctx.Err()
	}
}
