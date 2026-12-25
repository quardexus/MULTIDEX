// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"errors"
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

// splitNativeCall separates a call that the provider itself reported, on the
// last line, from the text before it.
func splitNativeCall(text string) (spoken, call string) {
	at := strings.LastIndexByte(text, '\n')
	return strings.TrimSpace(text[:max(at, 0)]), text[at+1:]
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
		if fenced && !hasAutomaticMemory(mode) {
			return nil, fmt.Errorf("tool control must not be fenced; nothing was executed. Send the raw JSON object directly starting with { and ending with }, without ``` or ```json backtick lines")
		}
		text = body
		prefixedControl = true
	} else if hasLineToolMarker(text) {
		if fenced && !hasAutomaticMemory(mode) {
			return nil, fmt.Errorf("tool control must not be fenced; nothing was executed. Send the raw JSON object directly starting with { and ending with }, without ``` or ```json backtick lines")
		}
		return parseLineToolReply(text, mode)
	} else if !fenced && hasXMLToolMarker(text) {
		return parseXMLToolReply(text, mode)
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
			if _, req, ok := extractTrailingToolControl(text, mode); ok {
				return req, nil
			}
			if _, call := trailingNamelessCall(text); call != nil {
				return nil, call
			}
			if call := mixedXMLCall(text); call != "" {
				return nil, fmt.Errorf("%w If you are only explaining a call, put the example in a code fence.", xmlToolRejection(call, mode))
			}
			return nil, fmt.Errorf("tool control was mixed with ordinary text; nothing was executed. If you intend to call a tool, return one complete tool_call JSON object as the entire reply, without commentary. If you are explaining or quoting a call, put the example in a code fence")
		}
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	value, err := uniqueValue(dec, 0)
	object, ok := value.(map[string]interface{})
	// OpenAI-style function wrapper in tools/8:
	// {"type":"function","function":{"name":"<known_tool>","arguments":{...}}}
	// or {"function":{"name":"<known_tool>","arguments":{...}}}
	if hasAutomaticMemory(mode) && err == nil && ok {
		if req, matched := parseFunctionWrapperEnvelope(text, int(dec.InputOffset()), object, fenced, mode); matched {
			return req, nil
		}
		if !fenced && namelessActivity(object) && strings.TrimSpace(text[dec.InputOffset():]) == "" {
			args, err := json.Marshal(object)
			return &ToolRequest{Name: "activity.set", Args: args}, err
		}
	}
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
		if !implicit || (fenced && (argumentKey != "args" || (toolNameKey(object) != "tool" && !(hasAutomaticMemory(mode) && toolNameKey(object) == "type")))) {
			if !prefixedControl {
				return nil, nil
			}
			if err != nil {
				return nil, describeToolJSONError(text, err, mode)
			}
			if ok && len(object) == 2 && toolNameKey(object) != "" && argumentKey != "" {
				implicit = true
			} else {
				return nil, fmt.Errorf("invalid tool_call envelope; nothing was executed. %s", toolReplyFormatHint)
			}
		}
	}
	if err != nil {
		return nil, describeToolJSONError(text, err, mode)
	}
	endOffset := int(dec.InputOffset())
	if _, err := dec.Token(); err != io.EOF {
		if !hasAutomaticMemory(mode) {
			return nil, fmt.Errorf("tool reply must contain exactly one object")
		}
		if endOffset < 0 {
			endOffset = 0
		}
		if endOffset > len(text) {
			endOffset = len(text)
		}
		tail := strings.TrimSpace(text[endOffset:])
		tailSnippet, _ := clipUTF8(tail, 48)
		switch {
		case strings.HasPrefix(tail, "}") || strings.HasPrefix(tail, "]"):
			return nil, fmt.Errorf("tool reply must contain exactly one object (extra closing %q after the root JSON object at byte %d); nothing was executed. Remove the extra trailing '}' or ']' so all delimiters are balanced", tailSnippet, endOffset)
		case strings.HasPrefix(tail, "{"):
			return nil, fmt.Errorf("tool reply must contain exactly one object (multiple JSON objects found at byte %d); nothing was executed. Send only ONE tool_call JSON object per reply and wait for its receipt before sending the next call", endOffset)
		default:
			return nil, fmt.Errorf("tool reply must contain exactly one object (unexpected trailing text %q at byte %d); nothing was executed. Return only the single JSON object with no surrounding prose or fences", tailSnippet, endOffset)
		}
	}
	if fenced && !hasAutomaticMemory(mode) {
		return nil, fmt.Errorf("tool control must not be fenced; nothing was executed. Send the raw JSON object directly starting with { and ending with }, without ``` or ```json backtick lines")
	}
	nameKey := "tool"
	omittedArgs := false
	if implicit {
		if len(object) != 2 || argumentKey == "" {
			return nil, fmt.Errorf("tool reply requires exactly one argument field; use args, not multiple aliases")
		}
		nameKey = toolNameKey(object)
	} else {
		_, hasTool := object["tool"]
		_, hasName := object["name"]
		if hasAutomaticMemory(mode) && object["type"] == "tool_call" && !hasTool && hasName && len(object) == 3 {
			nameKey = "name"
			argumentKey = toolArgumentKey(object)
			if argumentKey == "" {
				return nil, fmt.Errorf("tool reply requires exactly type, tool and args; nothing was executed. Use {\"type\":\"tool_call\",\"tool\":\"<tool_name>\",\"args\":{...}} with \"tool\" (not \"name\" or \"function\"), one \"args\" object, and no extra top-level fields")
			}
		} else if hasAutomaticMemory(mode) && object["type"] == "tool_call" && len(object) == 2 && (hasTool != hasName) {
			nameKey = "tool"
			if !hasTool {
				nameKey = "name"
			}
			cand, ok := object[nameKey].(string)
			if !ok || cand == "" {
				return nil, fmt.Errorf("tool name is missing; nothing was executed. Use {\"type\":\"tool_call\",\"tool\":\"<tool_name>\",\"args\":{...}} with \"tool\" (not \"name\" or \"function\") and a nonempty tool name from this conversation's catalogue")
			}
			if _, known := ToolContractForMode(cand, mode); !known {
				return nil, fmt.Errorf("unknown tool %q; nothing was executed. Choose an exact tool name from this conversation's Multidex tool catalogue (to invoke an installed app's capability, call apps.call with {\"app\":\"<app>\",\"tool\":\"<capability>\",\"args\":{...}}; do not call external runner tools such as bash or write_file)", cand)
			}
			omittedArgs = true
		} else {
			if len(object) != 3 || object["type"] != "tool_call" {
				if hasAutomaticMemory(mode) {
					return nil, fmt.Errorf("tool reply requires exactly type, tool and args; nothing was executed. Use {\"type\":\"tool_call\",\"tool\":\"<tool_name>\",\"args\":{...}} with \"tool\" (not \"name\" or \"function\"), one \"args\" object, and no extra top-level fields")
				}
				return nil, fmt.Errorf("tool reply requires exactly type, tool and args")
			}
			argumentKey = toolArgumentKey(object)
			if argumentKey == "" {
				if hasAutomaticMemory(mode) {
					return nil, fmt.Errorf("tool reply requires exactly type, tool and args; nothing was executed. Use {\"type\":\"tool_call\",\"tool\":\"<tool_name>\",\"args\":{...}} with \"tool\" (not \"name\" or \"function\"), one \"args\" object, and no extra top-level fields")
				}
				return nil, fmt.Errorf("tool reply requires exactly type, tool and args")
			}
		}
	}
	name, ok := object[nameKey].(string)
	if !ok || name == "" {
		if hasAutomaticMemory(mode) {
			return nil, fmt.Errorf("tool name is missing; nothing was executed. Use {\"type\":\"tool_call\",\"tool\":\"<tool_name>\",\"args\":{...}} with \"tool\" (not \"name\" or \"function\") and a nonempty tool name from this conversation's catalogue")
		}
		return nil, fmt.Errorf("tool name is missing")
	}
	var args []byte
	if omittedArgs {
		args = []byte("{}")
	} else {
		if _, ok := object[argumentKey].(map[string]interface{}); !ok {
			if hasAutomaticMemory(mode) {
				return nil, fmt.Errorf("tool args must be an object; nothing was executed. Pass a JSON object such as \"args\":{...}, not a JSON-encoded string or array")
			}
			return nil, fmt.Errorf("tool args must be an object")
		}
		if _, ok := ToolContractForMode(name, mode); !ok {
			if hasAutomaticMemory(mode) {
				return nil, fmt.Errorf("unknown tool %q; nothing was executed. Choose an exact tool name from this conversation's Multidex tool catalogue (to invoke an installed app's capability, call apps.call with {\"app\":\"<app>\",\"tool\":\"<capability>\",\"args\":{...}}; do not call external runner tools such as bash or write_file)", name)
			}
			return nil, fmt.Errorf("unknown tool %q", name)
		}
		var mErr error
		args, mErr = json.Marshal(object[argumentKey])
		if mErr != nil {
			return nil, mErr
		}
	}
	if len(args) > 256<<10 {
		return nil, fmt.Errorf("tool arguments exceed 256 KiB; change a large existing file with replace operations (exact search and replacement) instead of a whole-file write, or split the change across builds")
	}
	if fenced && destroys(name) {
		return nil, fmt.Errorf("%s removes or cancels something, so a call in a code fence counts as an example; nothing was executed. To run it, send the raw JSON object as the entire reply", name)
	}
	return &ToolRequest{Name: name, Args: args}, nil
}

func parseFunctionWrapperEnvelope(text string, endOffset int, object map[string]interface{}, fenced bool, mode string) (*ToolRequest, bool) {
	if fenced {
		return nil, false
	}
	isTypeFunc := len(object) == 2 && object["type"] == "function"
	isBareFunc := len(object) == 1
	if !isTypeFunc && !isBareFunc {
		return nil, false
	}
	fn, ok := object["function"].(map[string]interface{})
	if !ok || len(fn) < 1 || len(fn) > 2 {
		return nil, false
	}
	if endOffset < 0 || endOffset > len(text) || strings.TrimSpace(text[endOffset:]) != "" {
		return nil, false
	}
	name, ok := fn["name"].(string)
	if !ok || name == "" {
		return nil, false
	}
	if _, known := ToolContractForMode(name, mode); !known {
		return nil, false
	}
	var args []byte
	if len(fn) == 1 {
		args = []byte("{}")
	} else {
		argKey := toolArgumentKey(fn)
		if argKey == "" {
			return nil, false
		}
		argObj, isObj := fn[argKey].(map[string]interface{})
		if !isObj {
			return nil, false
		}
		var err error
		args, err = json.Marshal(argObj)
		if err != nil {
			return nil, false
		}
	}
	if len(args) > 256<<10 {
		return nil, false
	}
	return &ToolRequest{Name: name, Args: args}, true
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

func describeToolJSONError(text string, err error, mode string) error {
	if !hasAutomaticMemory(mode) || err == nil {
		return err
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		summary := summarizeUnclosedJSON(text)
		return fmt.Errorf("incomplete JSON tool call (%v; reply ended with %s); nothing was executed. Return one complete, balanced JSON object starting with '{' and ending with '}'. If staging or building large files (apps.stage / apps.build), split changes across smaller apps.stage calls or use targeted replace edits so the output is not cut off", err, summary)
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		snippet := jsonErrorSnippet(text, int(syntaxErr.Offset))
		return fmt.Errorf("invalid JSON syntax in tool call (%v at byte %d near %q); nothing was executed. Check matching '{' '}' and '[' ']' delimiters around that position, remove extra braces or trailing commas, and JSON-escape every double quote (\\\"), backslash (\\\\), and newline (\\n) inside string values", err, syntaxErr.Offset, snippet)
	}
	return fmt.Errorf("%v; nothing was executed. Ensure every JSON object has unique string keys and valid JSON syntax", err)
}

func summarizeUnclosedJSON(text string) string {
	var braces, brackets int
	inString, escaped := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			braces++
		case '}':
			if braces > 0 {
				braces--
			}
		case '[':
			brackets++
		case ']':
			if brackets > 0 {
				brackets--
			}
		}
	}
	var parts []string
	if inString {
		parts = append(parts, "an unclosed string")
	}
	if brackets > 0 {
		parts = append(parts, fmt.Sprintf("%d unclosed '['", brackets))
	}
	if braces > 0 {
		parts = append(parts, fmt.Sprintf("%d unclosed '{'", braces))
	}
	if len(parts) == 0 {
		return "truncated JSON"
	}
	return strings.Join(parts, ", ")
}

func jsonErrorSnippet(text string, offset int) string {
	if offset < 0 {
		offset = 0
	}
	if offset > len(text) {
		offset = len(text)
	}
	start := max(0, offset-32)
	end := min(len(text), offset+32)
	for start > 0 && (text[start]&0xC0) == 0x80 {
		start--
	}
	for end < len(text) && (text[end]&0xC0) == 0x80 {
		end++
	}
	return text[start:end]
}

// possibleToolReply: the text so far can still become a call. Ordinary code and
// JSON must not match: a match stays hidden, and is lost at the output limit.
func possibleToolReply(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "`" || trimmed == "``" {
		return true
	}
	if fenced, ok := strings.CutPrefix(trimmed, "```"); ok {
		_, body, begun := strings.Cut(fenced, "\n")
		body = strings.TrimSpace(body)
		return !begun || body == "" || possibleCallStart(body)
	}
	return possibleCallStart(trimmed) || possibleXMLToolReply(trimmed)
}

func possibleCallStart(text string) bool {
	return strings.HasPrefix(text, "{") && inlineToolJSONPrefix(text) || hasLineToolMarker(text) || possiblePrefixedToolJSON(text)
}
