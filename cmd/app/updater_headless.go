// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package main

import (
	"context"
)

// Called only after the real server readiness probe succeeds. A headless host
// has no nativeUpdateReady bridge, but still participates in the same exact
// version/PID health handshake and acceptance/rollback protocol as desktop.
func signalHeadlessUpdateReady(ctx context.Context, healthPath, version string) error {
	if healthPath == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	signalUpdateHealthy(healthPath, version)
	return nil
}
