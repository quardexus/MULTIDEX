// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"fmt"
	"time"
)

// A completed turn precedes app-server's native-store flush and normal exit.
// That shutdown gets its own grace instead of the short forced-stop budget.
// Stop still cancels this wait immediately; only an actual zero exit is clean.
var codexNativeExitGrace = 20 * time.Second

func closeCodexAppTerminal(ctx context.Context, client nativeCodexClient, phase string) error {
	closeCtx, cancel := context.WithTimeout(ctx, codexNativeExitGrace)
	defer cancel()
	if err := client.CloseGracefully(closeCtx); err != nil {
		return fmt.Errorf("Codex app-server %s: %w", phase, err)
	}
	return nil
}
