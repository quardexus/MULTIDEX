// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const toolReplyFormatHint = `Return one complete JSON object as the entire reply, for example {"type":"tool_call","tool":"instructions.read","args":{"topic":"tools"}}. Use the intended tool's exact name and argument schema. No XML, code fences or surrounding prose.`

// Leading tags of the call dialects local models write instead of JSON, also
// without a <tool_call> wrapper: <invoke name=...> and <function=name>, plus
// special-token markers such as <|tool_call|> and [TOOL_CALLS].
var xmlToolMarkers = [...]string{"<tool_call", "<tool_calls", "<function_calls", "<invoke", "<function=", "<|tool_call", "<|tool_calls", "[TOOL_CALLS]"}

// Reserve only a leading tool-control envelope, including an unfinished tag.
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

func xmlToolRejection(text, mode string) error {
	if hasAutomaticMemory(mode) {
		if known := detectedXMLToolName(text, mode); known != "" {
			return fmt.Errorf("unsupported XML tool-call format; nothing was executed. %s Do not use XML tags (<tool_call>, <function=...>, <parameter=...>, <invoke>) or [TOOL_CALLS]; to call %s, output only: {\"type\":\"tool_call\",\"tool\":%q,\"args\":{...}}", toolReplyFormatHint, known, known)
		}
		return fmt.Errorf("unsupported XML tool-call format; nothing was executed. %s Do not use XML tags (<tool_call>, <function=...>, <parameter=...>, <invoke>) or [TOOL_CALLS] tokens.", toolReplyFormatHint)
	}
	return fmt.Errorf("unsupported XML tool-call format; nothing was executed. %s", toolReplyFormatHint)
}

// parseXMLToolReply accepts ONLY complete, balanced, single-call XML or
// special-token tool envelopes in tools/8, strictly typed against the tool's
// declared JSON schema. Anything truncated, malformed, ambiguous, or unknown
// falls back to xmlToolRejection without executing.
func parseXMLToolReply(text, mode string) (*ToolRequest, error) {
	if !hasAutomaticMemory(mode) {
		return nil, xmlToolRejection(text, mode)
	}
	trimmed := strings.TrimSpace(text)
	// Special-token JSON wrapper: <|tool_call|>... (optional close token)
	if strings.HasPrefix(trimmed, "<|tool_call|>") {
		inner := strings.TrimSpace(strings.TrimPrefix(trimmed, "<|tool_call|>"))
		for _, closer := range []string{"</|tool_call|>", "<|tool_call_end|>", "<|call_end|>"} {
			if strings.HasSuffix(inner, closer) {
				inner = strings.TrimSpace(strings.TrimSuffix(inner, closer))
				break
			}
		}
		if strings.HasPrefix(inner, "{") {
			if req, err := parseToolReplyForMode(inner, mode); err == nil && req != nil {
				return req, nil
			} else if err != nil {
				return nil, err
			}
		}
		return nil, xmlToolRejection(text, mode)
	}
	// Mistral [TOOL_CALLS] followed by single JSON object or 1-element array
	if strings.HasPrefix(trimmed, "[TOOL_CALLS]") {
		inner := strings.TrimSpace(strings.TrimPrefix(trimmed, "[TOOL_CALLS]"))
		if strings.HasPrefix(inner, "{") {
			if req, err := parseToolReplyForMode(inner, mode); err == nil && req != nil {
				return req, nil
			} else if err != nil {
				return nil, err
			}
		}
		if strings.HasPrefix(inner, "[") {
			dec := json.NewDecoder(strings.NewReader(inner))
			dec.UseNumber()
			val, err := uniqueValue(dec, 0)
			if err == nil {
				if _, eofErr := dec.Token(); eofErr == io.EOF {
					if arr, ok := val.([]interface{}); ok {
						if len(arr) > 1 {
							return nil, fmt.Errorf("tool reply must contain exactly one object (multiple JSON objects found in [TOOL_CALLS]); nothing was executed. Send only ONE tool_call JSON object per reply and wait for its receipt before sending the next call")
						}
						if len(arr) == 1 {
							if encoded, mErr := json.Marshal(arr[0]); mErr == nil {
								if req, pErr := parseToolReplyForMode(string(encoded), mode); pErr == nil && req != nil {
									return req, nil
								} else if pErr != nil {
									return nil, pErr
								}
							}
						}
					}
				}
			}
		}
		return nil, xmlToolRejection(text, mode)
	}
	// Optional outer wrapper: <tool_call>...</tool_call> or <function_calls>...</function_calls>
	inner := trimmed
	if strings.HasPrefix(inner, "<tool_call>") {
		if !strings.HasSuffix(inner, "</tool_call>") {
			return nil, xmlToolRejection(text, mode)
		}
		inner = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(inner, "<tool_call>"), "</tool_call>"))
		if strings.HasPrefix(inner, "{") {
			if req, err := parseToolReplyForMode(inner, mode); err == nil && req != nil {
				return req, nil
			} else if err != nil {
				return nil, err
			}
			return nil, xmlToolRejection(text, mode)
		}
	}
	if strings.HasPrefix(inner, "<function_calls>") {
		if !strings.HasSuffix(inner, "</function_calls>") {
			return nil, xmlToolRejection(text, mode)
		}
		inner = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(inner, "<function_calls>"), "</function_calls>"))
	}
	// Parse exactly one <function=NAME>...</function> or <invoke name="NAME">...</invoke>
	name, body, ok := parseXMLSingleCallBlock(inner)
	if !ok {
		return nil, xmlToolRejection(text, mode)
	}
	params, ok := parseXMLParameters(body)
	if !ok {
		return nil, xmlToolRejection(text, mode)
	}
	if name == "tool_call" {
		toolName, hasTool := params["tool"]
		rawArgs, hasArgs := params["args"]
		if !hasTool || !hasArgs || len(params) != 2 {
			return nil, xmlToolRejection(text, mode)
		}
		toolName = strings.TrimSpace(toolName)
		if toolName == "" {
			return nil, xmlToolRejection(text, mode)
		}
		argsVal, err := decodeStrictXMLJSON(rawArgs)
		if err != nil {
			return nil, xmlToolRejection(text, mode)
		}
		if _, isObj := argsVal.(map[string]interface{}); !isObj {
			return nil, xmlToolRejection(text, mode)
		}
		quotedName, _ := json.Marshal(toolName)
		encodedArgs, err := json.Marshal(argsVal)
		if err != nil {
			return nil, xmlToolRejection(text, mode)
		}
		canonical := `{"type":"tool_call","tool":` + string(quotedName) + `,"args":` + string(encodedArgs) + `}`
		return parseToolReplyForMode(canonical, mode)
	}
	contract, known := ToolContractForMode(name, mode)
	if !known {
		return nil, xmlToolRejection(text, mode)
	}
	props := schemaProperties(contract)
	argsObj := map[string]interface{}{}
	if _, schemaHasArgs := props["args"]; !schemaHasArgs {
		if rawArgs, hasArgs := params["args"]; hasArgs {
			onlyArgs := len(params) == 1 || (len(params) == 2 && strings.TrimSpace(params["tool"]) == name)
			if onlyArgs {
				val, err := decodeStrictXMLJSON(rawArgs)
				if err != nil {
					return nil, xmlToolRejection(text, mode)
				}
				obj, isObj := val.(map[string]interface{})
				if !isObj {
					return nil, xmlToolRejection(text, mode)
				}
				argsObj = obj
				goto marshal
			}
		}
	}
	for k, v := range params {
		typ := schemaPropertyType(props, k)
		coerced, err := coerceXMLParam(v, typ)
		if err != nil {
			return nil, xmlToolRejection(text, mode)
		}
		argsObj[k] = coerced
	}
marshal:
	quotedName, _ := json.Marshal(name)
	encodedArgs, err := json.Marshal(argsObj)
	if err != nil {
		return nil, xmlToolRejection(text, mode)
	}
	canonical := `{"type":"tool_call","tool":` + string(quotedName) + `,"args":` + string(encodedArgs) + `}`
	return parseToolReplyForMode(canonical, mode)
}

func parseXMLSingleCallBlock(s string) (name, body string, ok bool) {
	if strings.HasPrefix(s, "<function=") {
		if !strings.HasSuffix(s, "</function>") {
			return "", "", false
		}
		rest := s[len("<function="):]
		gt := strings.IndexByte(rest, '>')
		if gt <= 0 {
			return "", "", false
		}
		name = strings.TrimSpace(rest[:gt])
		if name == "" || strings.ContainsAny(name, " \t\r\n<>/=\"'") {
			return "", "", false
		}
		body = rest[gt+1 : len(rest)-len("</function>")]
		if strings.Contains(body, "<function=") || strings.Contains(body, "</function>") {
			return "", "", false
		}
		return name, body, true
	}
	if strings.HasPrefix(s, "<invoke ") {
		if !strings.HasSuffix(s, "</invoke>") {
			return "", "", false
		}
		rest := s[len("<invoke "):]
		gt := strings.IndexByte(rest, '>')
		if gt <= 0 {
			return "", "", false
		}
		attr := strings.TrimSpace(rest[:gt])
		var parsed string
		switch {
		case strings.HasPrefix(attr, `name="`) && strings.HasSuffix(attr, `"`):
			parsed = strings.TrimSuffix(strings.TrimPrefix(attr, `name="`), `"`)
		case strings.HasPrefix(attr, `name='`) && strings.HasSuffix(attr, `'`):
			parsed = strings.TrimSuffix(strings.TrimPrefix(attr, `name='`), `'`)
		default:
			return "", "", false
		}
		name = strings.TrimSpace(parsed)
		if name == "" || strings.ContainsAny(name, " \t\r\n<>/=\"'") {
			return "", "", false
		}
		body = rest[gt+1 : len(rest)-len("</invoke>")]
		if strings.Contains(body, "<invoke ") || strings.Contains(body, "</invoke>") {
			return "", "", false
		}
		return name, body, true
	}
	return "", "", false
}

func parseXMLParameters(body string) (map[string]string, bool) {
	out := map[string]string{}
	rest := body
	for {
		rest = strings.TrimLeft(rest, " \t\r\n")
		if rest == "" {
			return out, true
		}
		var key string
		var afterOpen string
		if strings.HasPrefix(rest, "<parameter=") {
			r := rest[len("<parameter="):]
			gt := strings.IndexByte(r, '>')
			if gt <= 0 {
				return nil, false
			}
			key = strings.TrimSpace(r[:gt])
			afterOpen = r[gt+1:]
		} else if strings.HasPrefix(rest, "<parameter ") {
			r := rest[len("<parameter "):]
			gt := strings.IndexByte(r, '>')
			if gt <= 0 {
				return nil, false
			}
			attr := strings.TrimSpace(r[:gt])
			switch {
			case strings.HasPrefix(attr, `name="`) && strings.HasSuffix(attr, `"`):
				key = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(attr, `name="`), `"`))
			case strings.HasPrefix(attr, `name='`) && strings.HasSuffix(attr, `'`):
				key = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(attr, `name='`), `'`))
			default:
				return nil, false
			}
			afterOpen = r[gt+1:]
		} else {
			return nil, false
		}
		if key == "" || strings.ContainsAny(key, " \t\r\n<>/=\"'") {
			return nil, false
		}
		if _, dup := out[key]; dup {
			return nil, false
		}
		closeIdx := strings.Index(afterOpen, "</parameter>")
		if closeIdx < 0 {
			return nil, false
		}
		val := afterOpen[:closeIdx]
		if strings.Contains(val, "<parameter=") || strings.Contains(val, "<parameter ") {
			return nil, false
		}
		// Strip at most one leading newline and one trailing newline.
		if strings.HasPrefix(val, "\r\n") {
			val = val[2:]
		} else if strings.HasPrefix(val, "\n") {
			val = val[1:]
		}
		if strings.HasSuffix(val, "\r\n") {
			val = val[:len(val)-2]
		} else if strings.HasSuffix(val, "\n") {
			val = val[:len(val)-1]
		}
		out[key] = val
		rest = afterOpen[closeIdx+len("</parameter>"):]
	}
}

func decodeStrictXMLJSON(raw string) (interface{}, error) {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(raw)))
	dec.UseNumber()
	val, err := uniqueValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing tokens in XML JSON parameter")
	}
	return val, nil
}

func schemaProperties(contract json.RawMessage) map[string]interface{} {
	var parsed struct {
		Input struct {
			Properties map[string]interface{} `json:"properties"`
		} `json:"input"`
	}
	if json.Unmarshal(contract, &parsed) != nil || parsed.Input.Properties == nil {
		return nil
	}
	return parsed.Input.Properties
}

func schemaPropertyType(props map[string]interface{}, key string) string {
	if props == nil {
		return ""
	}
	entry, ok := props[key].(map[string]interface{})
	if !ok {
		return ""
	}
	typ, _ := entry["type"].(string)
	return typ
}

func coerceXMLParam(raw, typ string) (interface{}, error) {
	switch typ {
	case "string":
		return raw, nil
	case "object":
		val, err := decodeStrictXMLJSON(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := val.(map[string]interface{}); !ok {
			return nil, fmt.Errorf("expected object")
		}
		return val, nil
	case "array":
		val, err := decodeStrictXMLJSON(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := val.([]interface{}); !ok {
			return nil, fmt.Errorf("expected array")
		}
		return val, nil
	case "integer", "number":
		val, err := decodeStrictXMLJSON(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := val.(json.Number); !ok {
			return nil, fmt.Errorf("expected number")
		}
		return val, nil
	case "boolean":
		switch strings.TrimSpace(raw) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		default:
			return nil, fmt.Errorf("expected boolean")
		}
	default:
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") || trimmed == "true" || trimmed == "false" || trimmed == "null" {
			if val, err := decodeStrictXMLJSON(trimmed); err == nil {
				return val, nil
			}
		}
		return raw, nil
	}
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
