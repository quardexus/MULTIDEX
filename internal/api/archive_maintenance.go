// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

// WithArchiveMaintenanceReady keeps optional archive compression off the
// desktop's first-paint path. Headless hosts need no readiness signal.
func WithArchiveMaintenanceReady(ready <-chan struct{}) ServerOption {
	return func(options *Server) { options.archiveMaintenanceReady = ready }
}
