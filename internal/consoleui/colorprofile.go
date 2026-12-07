// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"os"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// syncColorProfile re-detects the terminal palette before the first frame.
//
// The screen styles are package-level values, so lipgloss locks its default
// renderer to whatever stdout looked like at import time. The unified Windows
// executable is GUI-subsystem: at import time it owns no console whatsoever, so
// the profile degrades to Ascii and every accent silently turns grey. Terminal
// modes attach a console only later, and the automatic probe still refuses it —
// stdout is a freshly reopened CONOUT$ handle, and the isatty check behind
// termenv does not recognise it. Since the host has already proven the handle is
// a console (see consoleIsColorCapable), the profile is asserted rather than
// guessed. Mutating the default renderer — rather than replacing it — is what
// makes the already-created styles pick the new palette up.
//
// A pipe, a redirect, NO_COLOR or TERM=dumb must still stay colourless.
func syncColorProfile() {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return
	}
	if profile := termenv.NewOutput(os.Stdout).Profile; profile != termenv.Ascii {
		lipgloss.SetColorProfile(profile)
		return
	}
	if profile, ok := consoleIsColorCapable(); ok {
		lipgloss.SetColorProfile(profile)
	}
}
