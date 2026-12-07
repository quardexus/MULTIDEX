// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

package main

// Non-Windows platforms can atomically rename a new executable over the
// running image, so applyPendingUpdate retains its in-process watchdog there.
func runUpdateHelperIfRequested() (bool, int) { return false, 0 }

func handoffPendingUpdate(_ *pendingUpdate) (bool, error) { return false, nil }

func cleanupCompletedUpdateHelper(_ string) {}
