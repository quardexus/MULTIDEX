// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"encoding/json"
	"io"
	"strings"
	"unicode"
)

// Claude can stream commentary and a later standalone control reply through
// the same delta callback. The authoritative final reply is parsed separately.
// Keep the commentary visible, but never paint the subsequent tool payload as
// an answer. This is display-only: PendingReply and the archive retain all bytes.
func visibleToolDraft(text string) string {
	if possibleToolReply(text) {
		return ""
	}
	inlineTick := 0
	for offset := 0; offset < len(text); {
		if text[offset] == '`' {
			run := 1
			for offset+run < len(text) && text[offset+run] == '`' {
				run++
			}
			if inlineTick == 0 {
				inlineTick = run
			} else if inlineTick == run {
				inlineTick = 0
			}
			offset += run
			continue
		}
		if inlineTick == 0 && text[offset] == '{' && (inlineToolJSONPrefix(text[offset:]) || opensArguments(text[:offset], text[offset:])) {
			return strings.TrimRightFunc(trimTrailingToolCallPrefix(text[:offset]), unicode.IsSpace)
		}
		if inlineTick == 0 && (text[offset] == '<' || text[offset] == '[') && possibleXMLToolReply(text[offset:]) {
			return strings.TrimRightFunc(text[:offset], unicode.IsSpace)
		}
		offset++
	}
	if lastNL := strings.LastIndexAny(text, "\r\n"); lastNL >= 0 {
		tail := strings.TrimLeft(text[lastNL+1:], " \t")
		if tail != "" && (possiblePrefixedToolJSON(tail) || possibleXMLToolReply(tail)) {
			return strings.TrimRightFunc(text[:lastNL], unicode.IsSpace)
		}
	}
	return text
}

func trimTrailingToolCallPrefix(prefix string) string {
	trimmed := strings.TrimRightFunc(prefix, unicode.IsSpace)
	trimmed = strings.TrimSuffix(trimmed, ":")
	if !strings.HasSuffix(trimmed, "tool_call") {
		return prefix
	}
	start := len(trimmed) - len("tool_call")
	if start > 0 {
		r := rune(trimmed[start-1])
		if !unicode.IsSpace(r) {
			return prefix
		}
	}
	return trimmed[:start]
}

func possibleKnownToolValue(dec *json.Decoder, text string, allowToolCall bool) bool {
	rest := strings.TrimLeftFunc(text[dec.InputOffset():], unicode.IsSpace)
	if rest == "" {
		return true
	}
	if !strings.HasPrefix(rest, ":") {
		return false
	}
	rest = strings.TrimLeftFunc(rest[1:], unicode.IsSpace)
	if rest == "" {
		return true
	}
	if allowToolCall && strings.HasPrefix(`"tool_call"`, rest) {
		return true
	}
	if strings.HasPrefix(rest, `"`) {
		partial := rest[1:]
		if !strings.ContainsAny(partial, `"\`) {
			for _, name := range toolNamesForMode(memoryAutoToolsMode) {
				if strings.HasPrefix(name, partial) {
					return true
				}
			}
		}
	}
	value, err := dec.Token()
	// A valid marker may escape characters ("to\u006fl_call"). Keep its
	// incomplete string hidden until JSON decoding can identify the value.
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return true
	}
	if err != nil {
		return false
	}
	s, ok := value.(string)
	if !ok {
		return false
	}
	if allowToolCall && (s == "tool_call" || s == "function") {
		return true
	}
	_, known := ToolContractForMode(s, memoryAutoToolsMode)
	return known
}

func inlineToolJSONPrefix(text string) bool {
	rest := strings.TrimLeftFunc(text[1:], unicode.IsSpace)
	// Hold partial first keys too: a brace/key must not flash before the next
	// chunk identifies the control envelope. Unrelated JSON becomes visible.
	for _, key := range []string{`"type"`, `"tool"`, `"name"`, `"args"`, `"parameters"`, `"arguments"`, `"function"`} {
		if strings.HasPrefix(key, rest) {
			return true
		}
	}
	dec := json.NewDecoder(strings.NewReader(text))
	if _, err := dec.Token(); err != nil {
		return false
	}
	key, err := dec.Token()
	if err != nil {
		return err == io.EOF || err == io.ErrUnexpectedEOF
	}
	switch key {
	case "args", "parameters", "arguments", "tool", "function":
		return true
	case "name":
		return possibleKnownToolValue(dec, text, false)
	case "type":
		return possibleKnownToolValue(dec, text, true)
	}
	return false
}
