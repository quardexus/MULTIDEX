// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "strings"

const toolReplyFormatHint = `Return one complete JSON object as the entire reply, for example {"type":"tool_call","tool":"instructions.read","args":{"topic":"tools"}}. Use the intended tool's exact name and argument schema. No XML, code fences or surrounding prose.`

// Leading tags of the call dialects local models write instead of JSON, also
// without a <tool_call> wrapper: <invoke name=...> and <function=name>, plus
// special-token markers such as <|tool_call|> and [TOOL_CALLS].
var xmlToolMarkers = [...]string{"<tool_call", "<tool_calls", "<function_calls", "<invoke", "<function=", "<|tool_call", "<|tool_calls", "[TOOL_CALLS]"}

// Reserve only a leading tool-control envelope, including an unfinished tag.
// This is detection for rejection, never XML parsing or argument extraction.
// Quoted examples, ordinary HTML and similarly named tags remain ordinary text.
func hasXMLToolMarker(text string) bool {
	for _, marker := range xmlToolMarkers {
		if strings.HasPrefix(text, marker) {
			rest := text[len(marker):]
			// "<function=" and "[TOOL_CALLS]" are self-delimiting; the others need a delimiter.
			if strings.HasSuffix(marker, "=") || marker == "[TOOL_CALLS]" || rest == "" || strings.ContainsRune(">|/ \t\r\n", rune(rest[0])) {
				return true
			}
		}
		if len(text) >= len("<tool_") && (strings.HasPrefix(text, "<") || strings.HasPrefix(text, "[TOOL_")) && strings.HasPrefix(marker, text) {
			return true
		}
	}
	return false
}

func possibleXMLToolReply(text string) bool {
	if hasXMLToolMarker(text) {
		return true
	}
	for _, marker := range xmlToolMarkers {
		if marker == "[TOOL_CALLS]" && !strings.HasPrefix(text, "[T") {
			continue
		}
		if text != "" && strings.HasPrefix(marker, text) {
			return true
		}
	}
	return false
}

// detectedXMLToolName inspects an already-rejected XML-like envelope only to
// print a concrete JSON example in the correction error. It never extracts
// arguments or executes anything.
func detectedXMLToolName(text, mode string) string {
	check := func(candidate string) string {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || candidate == "tool_call" {
			return ""
		}
		if _, ok := ToolContractForMode(candidate, mode); ok {
			return candidate
		}
		return ""
	}
	for _, prefix := range []string{"<function=", `<invoke name="`, `<invoke name='`} {
		if idx := strings.Index(text, prefix); idx >= 0 {
			rest := text[idx+len(prefix):]
			end := strings.IndexAny(rest, `>"' /	`+"\r\n")
			if end > 0 {
				if name := check(rest[:end]); name != "" {
					return name
				}
			}
		}
	}
	if idx := strings.Index(text, `"tool"`); idx >= 0 {
		rest := strings.TrimLeft(text[idx+len(`"tool"`):], " \t\r\n")
		if strings.HasPrefix(rest, ":") {
			rest = strings.TrimLeft(rest[1:], " \t\r\n")
			if strings.HasPrefix(rest, `"`) {
				rest = rest[1:]
				if end := strings.IndexByte(rest, '"'); end > 0 {
					if name := check(rest[:end]); name != "" {
						return name
					}
				}
			}
		}
	}
	return ""
}
