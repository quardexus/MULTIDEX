// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"os"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"golang.org/x/term"
)

// resizePollInterval balances how quickly the workspace reflows after the user
// drags the window against the cost of one GetConsoleScreenBufferInfo-class
// syscall per tick. A quarter of a second reads as immediate.
const resizePollInterval = 250 * time.Millisecond

// watchWindowSize polls the terminal and reports every size change as a
// tea.WindowSizeMsg.
//
// Unix delivers SIGWINCH, but Windows has no resize signal: Bubble Tea only
// learns a new size next to some other console input, so a dragged window left
// the workspace laid out for the old geometry until a key was pressed. Polling
// is the one mechanism that behaves the same under conhost, Windows Terminal
// and an SSH session; a duplicate size is suppressed, so on platforms where
// resize events do arrive this watcher stays silent.
func watchWindowSize(ctx context.Context, send func(tea.Msg), size func() (width, height int, ok bool)) {
	ticker := time.NewTicker(resizePollInterval)
	defer ticker.Stop()
	lastWidth, lastHeight := -1, -1
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			width, height, ok := size()
			if !ok || (width == lastWidth && height == lastHeight) {
				continue
			}
			lastWidth, lastHeight = width, height
			send(tea.WindowSizeMsg{Width: width, Height: height})
		}
	}
}

// stdoutWindowSize reads the live window rectangle of the attached terminal.
// The x/term implementation measures the visible window, not the scrollback
// buffer, which is exactly what the layout needs under legacy conhost.
func stdoutWindowSize() (int, int, bool) {
	width, height, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}
