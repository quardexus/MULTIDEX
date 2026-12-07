// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"
)

// Codex's output-schema transport requires every property to be required.
// Keep the archived host contract immutable: optional properties become
// required nullable values only in the schema sent to this transport.
func codexStructuredSchema(output StructuredOutput) (json.RawMessage, error) {
	if err := validateStructuredOutput(output); err != nil {
		return nil, err
	}
	var schema map[string]any
	if err := json.Unmarshal(output.Schema, &schema); err != nil {
		return nil, err
	}
	if err := strictCodexSchema(schema); err != nil {
		return nil, err
	}
	return json.Marshal(schema)
}

func strictCodexSchema(schema map[string]any) error {
	switch schema["type"] {
	case "object":
		properties, ok := schema["properties"].(map[string]any)
		if !ok || schema["additionalProperties"] != false {
			return fmt.Errorf("Codex structured output requires a closed host object")
		}
		required := structuredRequiredKeys(schema)
		keys := make([]string, 0, len(properties))
		for key, value := range properties {
			child, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("Codex structured output has an invalid property schema")
			}
			if err := strictCodexSchema(child); err != nil {
				return err
			}
			if !required[key] {
				properties[key] = map[string]any{"anyOf": []any{child, map[string]any{"type": "null"}}}
			}
			keys = append(keys, key)
		}
		sort.Strings(keys)
		schema["required"] = keys
	case "array":
		child, ok := schema["items"].(map[string]any)
		if !ok {
			return fmt.Errorf("Codex structured output has an invalid array schema")
		}
		return strictCodexSchema(child)
	case "string", "integer":
	default:
		return fmt.Errorf("Codex structured output has an unsupported host schema type")
	}
	return nil
}

func structuredRequiredKeys(schema map[string]any) map[string]bool {
	keys := make(map[string]bool)
	for _, value := range schema["required"].([]any) {
		keys[value.(string)] = true
	}
	return keys
}

// Convert only transport nulls for canonically optional properties back to
// absence. Required nulls, unknown/duplicate keys and malformed/oversized JSON
// stay invalid; the original host validator decides what may be published.
func normalizeCodexStructuredResult(output StructuredOutput, text string) (string, error) {
	if err := validateStructuredOutput(output); err != nil {
		return "", err
	}
	if err := validateStructuredResult(output, text); err == nil {
		return text, nil
	}
	invalid := fmt.Errorf("Codex structured response does not match %s", output.Contract)
	if len(text) > 1<<20 || !utf8.ValidString(text) {
		return "", invalid
	}
	var schema map[string]any
	if json.Unmarshal(output.Schema, &schema) != nil {
		return "", invalid
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	value, err := readCodexStructuredValue(decoder, schema, 0)
	if err != nil {
		return "", invalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return "", invalid
	}
	raw, err := json.Marshal(value)
	if err != nil || validateStructuredResult(output, string(raw)) != nil {
		return "", invalid
	}
	return string(raw), nil
}

func readCodexStructuredValue(decoder *json.Decoder, schema map[string]any, depth int) (any, error) {
	invalid := fmt.Errorf("invalid Codex structured value")
	if depth > 32 || schema == nil {
		return nil, invalid
	}
	value, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, nil
	}
	switch schema["type"] {
	case "object":
		if value != json.Delim('{') {
			return nil, invalid
		}
		properties, _ := schema["properties"].(map[string]any)
		required := structuredRequiredKeys(schema)
		seen := make(map[string]bool)
		object := make(map[string]any)
		for decoder.More() {
			token, err := decoder.Token()
			key, ok := token.(string)
			if err != nil || !ok || seen[key] {
				return nil, invalid
			}
			seen[key] = true
			child, ok := properties[key].(map[string]any)
			if !ok {
				return nil, invalid
			}
			item, err := readCodexStructuredValue(decoder, child, depth+1)
			if err != nil {
				return nil, err
			}
			if item != nil || required[key] {
				object[key] = item
			}
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim('}') {
			return nil, invalid
		}
		return object, nil
	case "array":
		if value != json.Delim('[') {
			return nil, invalid
		}
		child, _ := schema["items"].(map[string]any)
		items := make([]any, 0)
		for decoder.More() {
			item, err := readCodexStructuredValue(decoder, child, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim(']') {
			return nil, invalid
		}
		return items, nil
	default:
		if _, delimiter := value.(json.Delim); delimiter {
			return nil, invalid
		}
		return value, nil
	}
}
