// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

// commandKey names a key of a Russian layout after the Latin letter on it:
// commands work without switching the layout.
func commandKey(key tea.KeyMsg) tea.KeyMsg {
	if key.Type != tea.KeyRunes || len(key.Runes) != 1 || key.Paste {
		return key
	}
	letter := key.Runes[0]
	index := slices.Index([]rune("йцукенгшщзхъфывапролджэячсмитьбю."), unicode.ToLower(letter))
	if index < 0 {
		return key
	}
	latin := rune("qwertyuiop[]asdfghjkl;'zxcvbnm,./"[index])
	if unicode.IsUpper(letter) {
		latin = unicode.ToUpper(latin)
	}
	key.Runes = []rune{latin}
	return key
}

// terminalProgram gives a program the console itself, not our reader of it.
type terminalProgram struct{ tea.ExecCommand }

func (program terminalProgram) SetStdin(io.Reader) { program.ExecCommand.SetStdin(os.Stdin) }

// moduleTerminals counts the programs that own the terminal now.
var moduleTerminals atomic.Int32

func (program terminalProgram) Run() error {
	moduleTerminals.Add(1)
	// The signal of a Ctrl+C may be delivered here after that program has ended.
	defer time.AfterFunc(time.Second, func() { moduleTerminals.Add(-1) })
	return program.ExecCommand.Run()
}

// NotifyContext is signal.NotifyContext, but Ctrl+C typed for a module that owns the terminal does not end the host.
func NotifyContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	// A closed terminal must not leave the modules running. Under nohup it is
	// not the end.
	if !signal.Ignored(syscall.SIGHUP) {
		signal.Notify(signals, syscall.SIGHUP)
	}
	go func() {
		for {
			select {
			case received := <-signals:
				if received != os.Interrupt || moduleTerminals.Load() == 0 {
					cancel()
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return ctx, func() { signal.Stop(signals); cancel() }
}

// typedText is what a key press or a paste adds to a text.
func typedText(key tea.KeyMsg) string {
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(key.Runes))
}
