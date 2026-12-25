// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package consoletext normalizes untrusted process output before it is placed
// inside a terminal user interface.
package consoletext

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

const tabWidth = 4

// Line removes terminal control sequences and constrains text to a single
// visual line. Width is measured in terminal cells, not bytes or runes, so
// wide and combining characters cannot make a Lip Gloss panel grow or wrap.
func Line(text string, width int) string {
	if width <= 0 {
		return ""
	}

	text = ansi.Strip(text)
	var clean strings.Builder
	clean.Grow(len(text))
	for _, character := range text {
		switch character {
		case '\t':
			clean.WriteString(strings.Repeat(" ", tabWidth))
		case '\r', '\n':
			clean.WriteByte(' ')
		default:
			// Bare/incomplete escape bytes and the remaining C0/C1 controls
			// must never reach the terminal. They can move the cursor, clear
			// the screen, or overwrite a neighboring panel.
			if !unseen(character) {
				clean.WriteRune(character)
			}
		}
	}

	result := clean.String()
	if ansi.StringWidth(result) <= width {
		return result
	}
	if width == 1 {
		return "…"
	}
	return ansi.Truncate(result, width, "…")
}

// unseen reports a character that shows nothing itself but could reorder or
// disguise the text around it, such as the fingerprint behind a name.
func unseen(character rune) bool {
	return unicode.IsControl(character) || unicode.Is(unicode.Bidi_Control, character) ||
		character == '\u200b' || character == '\u2060' || character == '\ufeff'
}

// Wrap applies the same control-sequence and control-character containment as
// Line, but preserves logical newlines and hard-wraps every result to width.
// It is intended for multi-line user/model text rendered inside a TUI panel.
func Wrap(text string, width int) []string {
	return wrap(text, width, func(clean string) string { return ansi.Hardwrap(clean, width, true) })
}

// Words is Wrap for prose: lines break between words, and only a word longer
// than the line is cut.
func Words(text string, width int) []string {
	return wrap(text, width, func(clean string) string { return ansi.Wrap(clean, width, "") })
}

func wrap(text string, width int, split func(string) string) []string {
	if width <= 0 {
		return nil
	}
	text = ansi.Strip(text)
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	var clean strings.Builder
	clean.Grow(len(text))
	for _, character := range text {
		switch character {
		case '\t':
			clean.WriteString(strings.Repeat(" ", tabWidth))
		case '\n':
			clean.WriteByte('\n')
		default:
			if !unseen(character) {
				clean.WriteRune(character)
			}
		}
	}
	lines := strings.Split(split(clean.String()), "\n")
	for index := range lines {
		if ansi.StringWidth(lines[index]) > width {
			lines[index] = ansi.Truncate(lines[index], width, "")
		}
	}
	return lines
}
