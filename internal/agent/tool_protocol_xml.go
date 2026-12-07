// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "strings"

const toolReplyFormatHint = `Return one complete JSON object as the entire reply, for example {"type":"tool_call","tool":"instructions.read","args":{"topic":"tools"}}. Use the intended tool's exact name and argument schema. No XML, code fences or surrounding prose.`

var xmlToolMarkers = [...]string{"<tool_call", "<tool_calls", "<function_calls"}

// Reserve only a leading tool-control envelope, including an unfinished tag.
// This is detection for rejection, never XML parsing or argument extraction.
// Quoted examples, ordinary HTML and similarly named tags remain ordinary text.
func hasXMLToolMarker(text string) bool {
	for _, marker := range xmlToolMarkers {
		if strings.HasPrefix(text, marker) {
			rest := text[len(marker):]
			if rest == "" || strings.ContainsRune(">/ \t\r\n", rune(rest[0])) {
				return true
			}
		}
		if len(text) >= len("<tool_") && strings.HasPrefix(marker, text) {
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
		if text != "" && strings.HasPrefix(marker, text) {
			return true
		}
	}
	return false
}
