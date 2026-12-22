// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// DeleteVariantCache is the explicit GUI action. The target stays fixed even
// when another window changes the resident model during confirmation.
func (h *BuiltinHost) DeleteVariantCache(ctx context.Context, id string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if _, _, ok := h.cacheVariant(id); !ok || id == "" {
		return 0, fmt.Errorf("unknown built-in variant %q", id)
	}
	if !h.PageConnected() {
		if err := awaitEngineWork(ctx, h.StartEngineWindow); err != nil {
			return 0, err
		}
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	unloaded := false
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		h.loadMu.Lock()
		epoch := h.engineEpoch.Load()
		blocked := h.probeEpoch == epoch && h.probeBlocked
		held := h.probeEpoch != epoch || blocked || h.adapterRecovery != nil || len(h.probing) > 0 || len(h.unloading) > 0
		busy, resident := h.busy[id], h.active == id
		// A queued model start may already be replacing the blocked worker.
		restart := blocked && !(h.probeRecoveryRunning && h.probeRecoveryEpoch == epoch)
		if restart {
			h.probeSuppressNext = true
		}
		h.loadMu.Unlock()
		if busy {
			return 0, fmt.Errorf("built-in variant %s is busy", id)
		}
		if restart {
			// Only a fresh worker may touch the cache after an unsettled probe.
			if err := awaitEngineWork(ctx, func() error { return h.replaceBlockedEngine(epoch) }); err != nil {
				return 0, err
			}
			continue
		}
		if h.PageConnected() && !held {
			if !resident {
				deleted, err := h.EvictVariantCache(ctx, id)
				// The reply this unload has just stopped may still hold its slot.
				if !unloaded || !errors.Is(err, ErrBuiltinGenerating) {
					return deleted, err
				}
			} else {
				h.unloadVariant(id)
				unloaded = true
			}
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}

// awaitEngineWork stops waiting when ctx ends. The work goes on: a worker
// left halfway would be of no use to anybody.
func awaitEngineWork(ctx context.Context, work func() error) error {
	done := make(chan error, 1)
	go func() { done <- work() }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func (h *BuiltinHost) replaceBlockedEngine(epoch uint64) error {
	_, err := h.restartEngineWindowForEpoch(epoch)
	if current := h.engineEpoch.Load(); current != epoch && h.readyForEpoch(current) {
		return nil
	}
	h.loadMu.Lock()
	h.probeSuppressNext = false // unused when the restart failed early
	h.loadMu.Unlock()
	if err == nil {
		err = errHostedPageNotConnected
	}
	return fmt.Errorf("restart the built-in engine after an interrupted cache probe: %w", err)
}
