// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

package main

func startBrowserFallbackTray(tooltip string, onOpen, onQuit func()) (fallbackTrayHandle, error) {
	return noopFallbackTray{}, nil
}
