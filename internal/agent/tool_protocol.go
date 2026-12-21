// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// uniqueValue retains a partial object on failure, solely to recognise a broken
// reserved control reply. No value is executable unless the entire parse passes.
func uniqueValue(dec *json.Decoder, depth int) (interface{}, error) {
	if depth > 64 {
		return nil, fmt.Errorf("JSON nesting exceeds 64")
	}
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, container := token.(json.Delim)
	if !container {
		return token, nil
	}
	if delim == '{' {
		out := map[string]interface{}{}
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return out, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return out, fmt.Errorf("object key is not a string")
			}
			if _, exists := out[key]; exists {
				return out, fmt.Errorf("duplicate JSON key %q", key)
			}
			value, err := uniqueValue(dec, depth+1)
			out[key] = value
			if err != nil {
				return out, err
			}
		}
		_, err := dec.Token()
		return out, err
	}
	if delim == '[' {
		out := []interface{}{}
		for dec.More() {
			value, err := uniqueValue(dec, depth+1)
			if err != nil {
				return out, err
			}
			out = append(out, value)
		}
		_, err := dec.Token()
		return out, err
	}
	return nil, fmt.Errorf("unexpected JSON delimiter")
}

func parseToolReply(reply string) (*ToolRequest, error) {
	return parseToolReplyForMode(reply, toolsMode)
}

func parseToolReplyForMode(reply, mode string) (*ToolRequest, error) {
	text := strings.TrimSpace(reply)
	fenced := false
	if strings.HasPrefix(text, "```") && strings.HasSuffix(text, "```") {
		if _, body, ok := strings.Cut(text, "\n"); ok {
			text = strings.TrimSpace(strings.TrimSuffix(body, "```"))
			fenced = true
		}
	}
	prefixedControl := false
	if body, ok := stripToolCallJSONPrefix(text); ok {
		if fenced {
			return nil, fmt.Errorf("tool control must not be fenced; nothing was executed. Send the raw JSON object directly starting with { and ending with }, without ``` or ```json backtick lines")
		}
		text = body
		prefixedControl = true
	} else if hasLineToolMarker(text) {
		if fenced {
			return nil, fmt.Errorf("tool control must not be fenced; nothing was executed. Send the raw JSON object directly starting with { and ending with }, without ``` or ```json backtick lines")
		}
		return parseLineToolReply(text, mode)
	} else if !fenced && hasXMLToolMarker(text) {
		return nil, fmt.Errorf("unsupported XML tool-call format; nothing was executed. %s", toolReplyFormatHint)
	}
	if !strings.HasPrefix(text, "{") {
		if hasAutomaticMemory(mode) && (strings.HasPrefix(text, "USER:\n") || strings.HasPrefix(text, "ASSISTANT:\n")) {
			if index := strings.LastIndex(text, "ASSISTANT:\n"); index >= 0 {
				body := strings.TrimSpace(text[index+len("ASSISTANT:\n"):])
				_, prefixed := stripToolCallJSONPrefix(body)
				if strings.HasPrefix(body, "{") || prefixed || strings.HasPrefix(body, "```") || hasLineToolMarker(body) || hasXMLToolMarker(body) {
					request, err := parseToolReplyForMode(body, mode)
					if request != nil || err != nil {
						return nil, fmt.Errorf("tool control must be one JSON object without transcript role labels or invented user messages")
					}
				}
			}
		}
		if hasAutomaticMemory(mode) && !fenced && hasMixedToolControl(text) {
			return nil, fmt.Errorf("tool control was mixed with ordinary text; nothing was executed. If you intend to call a tool, return one complete tool_call JSON object as the entire reply, without commentary. If you are explaining or quoting a call, put the example in a code fence")
		}
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	value, err := uniqueValue(dec, 0)
	object, ok := value.(map[string]interface{})
	// A complete envelope may put type after a duplicate key. Recognise the
	// reserved type independently, then still require the unique parse to pass.
	var marker struct {
		Type string `json:"type"`
	}
	reserved := json.Unmarshal([]byte(text), &marker) == nil && marker.Type == "tool_call"
	implicit := implicitToolReplyMarker(text, object, err, mode)
	argumentKey := toolArgumentKey(object)
	if !reserved && (!ok || object["type"] != "tool_call") {
		// Recognise only an exact standalone envelope for a known tool. A
		// partial object can enter format recovery, but execution still requires
		// the unique parse, EOF and object arguments below. Quoted alias examples
		// remain ordinary text; the original args-fence rejection is unchanged.
		if !implicit || (fenced && (argumentKey != "args" || toolNameKey(object) != "tool")) {
			if !prefixedControl {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if ok && len(object) == 2 && toolNameKey(object) != "" && argumentKey != "" {
				implicit = true
			} else {
				return nil, fmt.Errorf("invalid tool_call envelope; nothing was executed. %s", toolReplyFormatHint)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("tool reply must contain exactly one object")
	}
	if fenced {
		return nil, fmt.Errorf("tool control must not be fenced; nothing was executed. Send the raw JSON object directly starting with { and ending with }, without ``` or ```json backtick lines")
	}
	nameKey := "tool"
	if implicit {
		if len(object) != 2 || argumentKey == "" {
			return nil, fmt.Errorf("tool reply requires exactly one argument field; use args, not multiple aliases")
		}
		nameKey = toolNameKey(object)
	} else {
		if len(object) != 3 || object["type"] != "tool_call" {
			return nil, fmt.Errorf("tool reply requires exactly type, tool and args")
		}
		argumentKey = toolArgumentKey(object)
		if argumentKey == "" {
			return nil, fmt.Errorf("tool reply requires exactly type, tool and args")
		}
	}
	name, ok := object[nameKey].(string)
	if !ok || name == "" {
		return nil, fmt.Errorf("tool name is missing")
	}
	if _, ok := object[argumentKey].(map[string]interface{}); !ok {
		return nil, fmt.Errorf("tool args must be an object")
	}
	if _, ok := ToolContractForMode(name, mode); !ok {
		return nil, fmt.Errorf("unknown tool %q", name)
	}
	args, err := json.Marshal(object[argumentKey])
	if err != nil {
		return nil, err
	}
	if len(args) > 256<<10 {
		return nil, fmt.Errorf("tool arguments exceed 256 KiB; change a large existing file with replace operations (exact search and replacement) instead of a whole-file write, or split the change across builds")
	}
	return &ToolRequest{Name: name, Args: args}, nil
}

// Alternate argument names are envelope aliases only. Never rewrite nested
// arguments or bypass the tool's normal schema, permissions and durable intent.
func toolArgumentKey(object map[string]interface{}) string {
	key := ""
	for _, candidate := range []string{"args", "parameters", "arguments"} {
		if _, exists := object[candidate]; exists {
			if key != "" {
				return ""
			}
			key = candidate
		}
	}
	return key
}

// An implicit envelope names its tool with tool, name, or a known tool value
// in type (when tool/name are absent and type is not "tool_call"); never more than one.
func toolNameKey(object map[string]interface{}) string {
	_, tool := object["tool"]
	_, name := object["name"]
	kind, hasType := object["type"]
	switch {
	case tool && !name:
		return "tool"
	case name && !tool && !hasType:
		return "name"
	case hasType && !tool && !name && kind != "tool_call":
		return "type"
	}
	return ""
}

func implicitToolEnvelope(object map[string]interface{}, mode string) bool {
	if len(object) < 2 {
		return false
	}
	nameKey := toolNameKey(object)
	if nameKey == "" {
		return false
	}
	name, named := object[nameKey].(string)
	if !named {
		return false
	}
	if _, known := ToolContractForMode(name, mode); !known {
		return false
	}
	for key := range object {
		switch key {
		case nameKey, "args", "parameters", "arguments":
		default:
			return false
		}
	}
	return true
}

// A duplicate inside arguments can stop the strict parser before a later tool
// field. Detect that envelope independently for rejection, like the reserved
// type marker above. These permissively decoded values are never dispatched;
// execution still requires the original unique parse to succeed.
func implicitToolReplyMarker(text string, object map[string]interface{}, parseErr error, mode string) bool {
	if implicitToolEnvelope(object, mode) {
		return true
	}
	if parseErr == nil {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var marker map[string]interface{}
	return dec.Decode(&marker) == nil && implicitToolEnvelope(marker, mode)
}

func stripToolCallJSONPrefix(text string) (string, bool) {
	if !strings.HasPrefix(text, "tool_call") {
		return "", false
	}
	rest := text[len("tool_call"):]
	if strings.HasPrefix(rest, ":") {
		rest = rest[1:]
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	if !strings.HasPrefix(rest, "{") {
		return "", false
	}
	return rest, true
}

func possiblePrefixedToolJSON(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix("tool_call", trimmed) {
		return true
	}
	if !strings.HasPrefix(trimmed, "tool_call") {
		return false
	}
	rest := trimmed[len("tool_call"):]
	if strings.HasPrefix(rest, ":") {
		rest = rest[1:]
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	return rest == "" || strings.HasPrefix(rest, "{")
}

func possibleToolReply(text string) bool {
	trimmed := strings.TrimSpace(text)
	// Hold an incomplete marker while streaming, just as we hold an opening
	// JSON brace. The final parser still requires a complete standalone call.
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "```") || trimmed == "`" || trimmed == "``" ||
		hasLineToolMarker(trimmed) || possiblePrefixedToolJSON(trimmed) || possibleXMLToolReply(trimmed)
}
