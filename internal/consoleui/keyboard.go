// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"io"
	"os"
	"slices"
	"strings"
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

// typedText is what a key press or a paste adds to a text.
func typedText(key tea.KeyMsg) string {
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(key.Runes))
}
