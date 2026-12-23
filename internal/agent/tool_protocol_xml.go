// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const toolReplyFormatHint = `Return one complete JSON object as the entire reply, for example {"type":"tool_call","tool":"instructions.read","args":{"topic":"tools"}}. Use the intended tool's exact name and argument schema. No XML, code fences or surrounding prose.`

// Leading tags and special tokens of the call dialects models fall back to instead of JSON.
var xmlToolMarkers = [...]string{"<tool_call", "<tool_calls", "<function_calls", "<invoke", "<function=", "<|tool_call", "<|tool_calls", "[TOOL_CALLS]"}

var xmlNamespace = regexp.MustCompile(`(</?)[A-Za-z][\w.-]*:`)

// plainXMLTag drops the namespace of the leading tag; open means that its name is still arriving.
func plainXMLTag(text string) (plain string, open bool) {
	if len(text) < 2 || text[0] != '<' || !isASCIIWordByte(text[1]) {
		return text, false
	}
	for i := 2; i < len(text); i++ {
		if text[i] == ':' {
			return "<" + text[i+1:min(len(text), i+33)], false
		}
		if !isASCIIWordByte(text[i]) && text[i] != '-' && text[i] != '.' {
			return text, false
		}
	}
	return text, true
}

// Reserve only a leading tool-control envelope, including an unfinished tag.
// Quoted examples, ordinary HTML and similarly named tags remain ordinary text.
func hasXMLToolMarker(text string) bool {
	text, _ = plainXMLTag(text)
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

// possibleXMLToolReply also holds a tag whose name is still arriving.
func possibleXMLToolReply(text string) bool {
	plain, open := plainXMLTag(text)
	if open || hasXMLToolMarker(text) {
		return true
	}
	text = plain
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

func xmlToolRejection(text, mode string) error {
	if hasAutomaticMemory(mode) {
		if known := detectedXMLToolName(text, mode); known != "" {
			return fmt.Errorf("unsupported XML tool-call format; nothing was executed. %s Do not use XML tags (<tool_call>, <function=...>, <parameter=...>, <invoke>) or [TOOL_CALLS]; to call %s, output only: {\"type\":\"tool_call\",\"tool\":%q,\"args\":{...}}", toolReplyFormatHint, known, known)
		}
		return fmt.Errorf("unsupported XML tool-call format; nothing was executed. %s Do not use XML tags (<tool_call>, <function=...>, <parameter=...>, <invoke>) or [TOOL_CALLS] tokens.", toolReplyFormatHint)
	}
	return fmt.Errorf("unsupported XML tool-call format; nothing was executed. %s", toolReplyFormatHint)
}

// parseXMLToolReply reads one JSON call inside a wrapper tag; a call written in tags is refused.
func parseXMLToolReply(text, mode string) (*ToolRequest, error) {
	text = strings.TrimSpace(text)
	if !hasAutomaticMemory(mode) {
		return nil, xmlToolRejection(text, mode)
	}
	inner := ""
	plain, _ := plainXMLTag(text)
	switch {
	case strings.HasPrefix(text, "<|tool_call|>"):
		inner = strings.TrimSpace(strings.TrimPrefix(text, "<|tool_call|>"))
		for _, closer := range []string{"</|tool_call|>", "<|tool_call_end|>", "<|call_end|>"} {
			if strings.HasSuffix(inner, closer) {
				inner = strings.TrimSpace(strings.TrimSuffix(inner, closer))
				break
			}
		}
	case strings.HasPrefix(text, "[TOOL_CALLS]"):
		inner = strings.TrimSpace(strings.TrimPrefix(text, "[TOOL_CALLS]"))
		if strings.HasPrefix(inner, "[") {
			var calls []json.RawMessage
			if json.Unmarshal([]byte(inner), &calls) != nil || len(calls) == 0 {
				break
			}
			if len(calls) > 1 {
				return nil, fmt.Errorf("tool reply must contain exactly one object (multiple JSON objects found in [TOOL_CALLS]); nothing was executed. Send only ONE tool_call JSON object per reply and wait for its receipt before sending the next call")
			}
			inner = string(calls[0])
		}
	case strings.HasPrefix(plain, "<tool_call>"):
		open, body, _ := strings.Cut(text, ">")
		if closer := "</" + open[1:] + ">"; strings.HasSuffix(body, closer) {
			inner = strings.TrimSpace(strings.TrimSuffix(body, closer))
		}
	}
	if strings.HasPrefix(inner, "{") {
		if request, err := parseToolReplyForMode(inner, mode); request != nil || err != nil {
			return request, err
		}
	}
	return nil, xmlToolRejection(text, mode)
}

// mixedXMLCall returns the first call written with tags among ordinary text.
func mixedXMLCall(text string) (call string) {
	scanMixedToolControl(text, func(start, end int) {
		if call == "" && hasXMLToolMarker(text[start:end]) {
			call = text[start:end]
		}
	})
	return call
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
	text = xmlNamespace.ReplaceAllString(text, "$1")
	for _, prefix := range []string{"<function=", `<invoke name="`, `<invoke name='`, "<parameter=tool>", `<parameter name="tool">`} {
		if idx := strings.Index(text, prefix); idx >= 0 {
			rest := strings.TrimSpace(text[idx+len(prefix):])
			end := strings.IndexAny(rest, `<>"' /	`+"\r\n")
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
