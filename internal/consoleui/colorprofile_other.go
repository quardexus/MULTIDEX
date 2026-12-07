//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import "github.com/muesli/termenv"

// consoleIsColorCapable exists for Windows only: elsewhere the process is handed
// a terminal that the automatic probe already recognises, so there is nothing to
// assert on top of it.
func consoleIsColorCapable() (termenv.Profile, bool) { return termenv.Ascii, false }
