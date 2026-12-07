// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

package main

import "unsafe"

// setWindowIcon is Windows-only: GTK and Cocoa take the window icon from the
// bundle/desktop entry rather than from a message sent to the window.
func setWindowIcon(_ unsafe.Pointer) {}
