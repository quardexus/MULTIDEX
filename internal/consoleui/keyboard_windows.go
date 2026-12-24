// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unsafe"

	tea "github.com/charmbracelet/bubbletea"
	"golang.org/x/sys/windows"
)

var readConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

// inputRecord is INPUT_RECORD with a key event in it.
type inputRecord struct {
	kind      uint16
	_         uint16
	down      int32
	repeat    uint16
	key, scan uint16
	char      uint16
	modifiers uint32
}

// keyboard reads the keys of the console as text. Bubble Tea's own reader
// loses signs missing from the keyboard layout and takes a pasted line break
// for Enter.
type keyboard struct {
	*os.File
	text []byte
	half rune   // first half of a character of two UTF-16 units
	tail string // of a spelled character that is cut between two messages
}

var spelled = regexp.MustCompile(`\\[0-9a-f]+;`)

func keyboardInput() []tea.ProgramOption {
	var mode uint32
	if windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) != nil {
		return nil // not a console
	}
	file, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	keys := &keyboard{File: file}
	return []tea.ProgramOption{tea.WithInput(keys), tea.WithFilter(keys.whole)}
}

// Read waits only a moment: an endless wait would take the first key from a
// program that is given the terminal.
func (keys *keyboard) Read(data []byte) (int, error) {
	handle := windows.Handle(keys.Fd())
	for wait := uint32(50); len(keys.text) < 64<<10; wait = 0 {
		if event, err := windows.WaitForSingleObject(handle, wait); err != nil {
			return 0, err
		} else if event != windows.WAIT_OBJECT_0 {
			break
		}
		var records [128]inputRecord
		var count uint32
		if done, _, err := readConsoleInput.Call(uintptr(handle), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&count))); done == 0 {
			return 0, err
		}
		keys.add(records[:count])
	}
	count := copy(data, keys.text)
	keys.text = keys.text[count:]
	return count, nil
}

func (keys *keyboard) add(records []inputRecord) {
	for _, record := range records {
		// A sign typed by its number comes with the release of Alt.
		if record.kind != 1 || record.char == 0 || record.down == 0 && record.key != windows.VK_MENU {
			continue
		}
		char := rune(record.char)
		if utf16.IsSurrogate(char) {
			if keys.half == 0 {
				keys.half = char
				continue
			}
			char, keys.half = utf16.DecodeRune(keys.half, char), 0
		}
		text := string(char)
		if char > unicode.MaxASCII || char == '\\' {
			// Bubble Tea reads other bytes in the code page of the system.
			text = fmt.Sprintf(`\%x;`, char)
			if bytes.HasSuffix(keys.text, []byte{27}) { // Alt with a letter of another alphabet
				keys.text = keys.text[:len(keys.text)-1]
				continue
			}
		}
		keys.text = append(keys.text, strings.Repeat(text, int(max(1, record.repeat)))...)
	}
}

// whole gives the characters back that add has spelled.
func (keys *keyboard) whole(_ tea.Model, message tea.Msg) tea.Msg {
	key, ok := message.(tea.KeyMsg)
	if !ok || key.Type != tea.KeyRunes {
		return message
	}
	text := keys.tail + string(key.Runes)
	keys.tail = ""
	if cut := strings.LastIndexByte(text, '\\'); cut >= 0 && !strings.Contains(text[cut:], ";") {
		text, keys.tail = text[:cut], text[cut:]
	}
	if text == "" {
		return nil
	}
	key.Runes = []rune(spelled.ReplaceAllStringFunc(text, func(code string) string {
		char, _ := strconv.ParseInt(code[1:len(code)-1], 16, 32)
		return string(rune(char))
	}))
	return key
}
