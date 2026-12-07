//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

// archiveDeletePending is false outside Windows: unlink removes a name
// atomically, so a permission error is a real error and is reported.
func archiveDeletePending(error) bool { return false }
