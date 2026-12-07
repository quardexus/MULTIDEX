// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"strings"
)

func hasLineToolMarker(text string) bool {
	line, _, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(line) == "tool_call"
}

// Some local models emit this unambiguous whole-message envelope instead of
// JSON. Normalize only its syntax; the canonical parser and execution path
// still enforce known tools, unique keys, argument schemas and permissions.
// Never search prose, code fences or reasoning for an executable command.
func parseLineToolReply(text, mode string) (*ToolRequest, error) {
	_, rest, _ := strings.Cut(text, "\n")
	name, args, found := strings.Cut(strings.TrimSpace(rest), "\n")
	if !found {
		return nil, lineToolFormatError()
	}
	name = strings.TrimSpace(name)
	if label, value, labelled := strings.Cut(name, ":"); labelled {
		if strings.TrimSpace(label) != "tool" && strings.TrimSpace(label) != "app_name" {
			return nil, lineToolFormatError()
		}
		name = strings.TrimSpace(value)
	}
	label, raw, found := strings.Cut(strings.TrimSpace(args), ":")
	if !found || strings.TrimSpace(label) != "args" || name == "" {
		return nil, lineToolFormatError()
	}
	if _, ok := ToolContractForMode(name, mode); !ok {
		return nil, fmt.Errorf("unknown tool %q; %w", name, lineToolFormatError())
	}
	// Limit normalization work as well as the final canonical argument size.
	if len(raw) > 1<<20 {
		return nil, fmt.Errorf("tool arguments are too large; %w", lineToolFormatError())
	}
	quotedName, _ := json.Marshal(name)
	envelope := `{"type":"tool_call","tool":` + string(quotedName) + `,"args":` + quoteToolArgumentKeys(raw) + `}`
	request, err := parseToolReplyForMode(envelope, mode)
	if err != nil || request == nil {
		return nil, fmt.Errorf("invalid line tool arguments: %v; %w", err, lineToolFormatError())
	}
	return request, nil
}

func lineToolFormatError() error {
	return fmt.Errorf(`return one complete JSON call, for example {"type":"tool_call","tool":"instructions.read","args":{"topic":"tools"}}; nothing was executed`)
}

// The only relaxed JSON rule is ASCII identifier keys (topic:"tools"). Values,
// punctuation, escapes and numbers remain JSON. Quoted strings are copied byte
// for byte, including embedded code. Duplicate keys are not collapsed here.
func quoteToolArgumentKeys(raw string) string {
	var out strings.Builder
	out.Grow(len(raw))
	inString, escaped, keyPosition := false, false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			out.WriteByte(c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString, keyPosition = true, false
			out.WriteByte(c)
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			out.WriteByte(c)
			continue
		}
		if keyPosition && toolKeyStart(c) {
			end := i + 1
			for end < len(raw) && (toolKeyStart(raw[end]) || raw[end] >= '0' && raw[end] <= '9') {
				end++
			}
			colon := end
			for colon < len(raw) && strings.ContainsRune(" \t\r\n", rune(raw[colon])) {
				colon++
			}
			if colon < len(raw) && raw[colon] == ':' {
				out.WriteByte('"')
				out.WriteString(raw[i:end])
				out.WriteByte('"')
				i = end - 1
				keyPosition = false
				continue
			}
		}
		out.WriteByte(c)
		keyPosition = c == '{' || c == ','
	}
	return out.String()
}

func toolKeyStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}
