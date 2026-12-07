// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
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
		if err := h.StartEngineWindow(); err != nil {
			return 0, err
		}
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		h.loadMu.Lock()
		held := h.probeEpoch != h.engineEpoch.Load() || h.probeBlocked || h.adapterRecovery != nil || len(h.probing) > 0 || len(h.unloading) > 0
		busy, resident := h.busy[id], h.active == id
		h.loadMu.Unlock()
		if busy {
			return 0, fmt.Errorf("built-in variant %s is busy", id)
		}
		if h.PageConnected() && !held {
			if !resident {
				return h.EvictVariantCache(ctx, id)
			}
			if err := h.unloadVariant(id); err != nil {
				return 0, err
			}
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}
