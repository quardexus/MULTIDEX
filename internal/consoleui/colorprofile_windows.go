//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"os"

	"github.com/muesli/termenv"
	"golang.org/x/sys/windows"
)

// consoleIsColorCapable asks the console itself, instead of trusting the isatty
// probe that fails for a reattached CONOUT$ handle.
//
// A handle that answers GetConsoleMode is a real console, never a pipe or a
// file, so a redirected build still returns false and stays colourless. Virtual
// terminal processing is switched on here as well: a console attached by a
// GUI-subsystem executable starts without it, and Bubble Tea would only enable
// it once it begins rendering — after the first frame already needed the palette.
func consoleIsColorCapable() (termenv.Profile, bool) {
	handle := windows.Handle(os.Stdout.Fd())
	var mode uint32
	if windows.GetConsoleMode(handle, &mode) != nil {
		return termenv.Ascii, false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING == 0 {
		if windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) != nil {
			// Pre-VT consoles (Windows 8 and older) colour through the legacy
			// 16-colour API that lipgloss cannot drive; stay monochrome.
			return termenv.Ascii, false
		}
	}
	return termenv.TrueColor, true
}
