// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This validator deliberately implements only the closed host-schema subset
// above. Unknown schema keywords fail closed, so extending a contract requires
// extending its validator too. Native grammar constrains decoding; this check
// remains authoritative for constraints the native converter might approximate.
func validateStructuredResult(output StructuredOutput, text string) error {
	if err := validateStructuredOutput(output); err != nil {
		return err
	}
	invalid := func() error { return fmt.Errorf("structured response does not match %s", output.Contract) }
	if len(text) > 1<<20 || !utf8.ValidString(text) {
		return invalid()
	}
	var schema map[string]any
	if json.Unmarshal(output.Schema, &schema) != nil {
		return invalid()
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if !validateStructuredValue(decoder, schema, 0) {
		return invalid()
	}
	if _, err := decoder.Token(); err != io.EOF {
		return invalid()
	}
	return nil
}

func validateStructuredValue(decoder *json.Decoder, schema map[string]any, depth int) bool {
	if depth > 32 || schema == nil {
		return false
	}
	for key := range schema {
		switch key {
		case "type", "additionalProperties", "properties", "required", "items", "minItems", "maxItems", "minimum", "maximum", "const", "enum", "minLength", "maxLength", "pattern":
		default:
			return false
		}
	}
	value, err := decoder.Token()
	if err != nil {
		return false
	}
	switch schema["type"] {
	case "object":
		if value != json.Delim('{') || schema["additionalProperties"] != false {
			return false
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			return false
		}
		seen := make(map[string]bool)
		for decoder.More() {
			token, err := decoder.Token()
			key, ok := token.(string)
			if err != nil || !ok || seen[key] {
				return false
			}
			child, ok := properties[key].(map[string]any)
			if !ok || !validateStructuredValue(decoder, child, depth+1) {
				return false
			}
			seen[key] = true
		}
		for _, key := range schema["required"].([]any) {
			if !seen[key.(string)] {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim('}')
	case "array":
		if value != json.Delim('[') {
			return false
		}
		child, ok := schema["items"].(map[string]any)
		if !ok {
			return false
		}
		count := 0
		for decoder.More() {
			count++
			if !structuredBound(schema, "maxItems", count, false) || !validateStructuredValue(decoder, child, depth+1) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim(']') && structuredBound(schema, "minItems", count, true)
	case "string":
		text, ok := value.(string)
		if !ok || !structuredBound(schema, "minLength", utf8.RuneCountInString(text), true) || !structuredBound(schema, "maxLength", utf8.RuneCountInString(text), false) {
			return false
		}
		if constant, exists := schema["const"]; exists && text != constant {
			return false
		}
		if choices, exists := schema["enum"].([]any); exists {
			found := false
			for _, choice := range choices {
				found = found || text == choice
			}
			if !found {
				return false
			}
		}
		if pattern, exists := schema["pattern"].(string); exists {
			matched, err := regexp.MatchString(pattern, text)
			if err != nil || !matched {
				return false
			}
		}
		return true
	case "integer":
		number, ok := value.(json.Number)
		if !ok || len(number) > 64 {
			return false
		}
		// Bound exponent work before arbitrary-precision parsing. Memory sizes
		// and offsets never need astronomical numbers, even in exponent form.
		if at := strings.IndexAny(string(number), "eE"); at >= 0 {
			exponent, err := strconv.Atoi(string(number)[at+1:])
			if err != nil || exponent < -64 || exponent > 64 {
				return false
			}
		}
		rational, ok := new(big.Rat).SetString(string(number))
		if !ok || !rational.IsInt() {
			return false
		}
		if constant, exists := schema["const"]; exists && !structuredIntMatches(rational, constant) {
			return false
		}
		if choices, exists := schema["enum"].([]any); exists {
			found := false
			for _, choice := range choices {
				found = found || structuredIntMatches(rational, choice)
			}
			if !found {
				return false
			}
		}
		for _, key := range []string{"minimum", "maximum"} {
			if bound, exists := schema[key].(float64); exists {
				comparison := rational.Cmp(new(big.Rat).SetFloat64(bound))
				if key == "minimum" && comparison < 0 || key == "maximum" && comparison > 0 {
					return false
				}
			}
		}
		return true
	default:
		return false
	}
}

func structuredIntMatches(value *big.Rat, expected any) bool {
	switch target := expected.(type) {
	case float64:
		rat := new(big.Rat).SetFloat64(target)
		return rat != nil && value.Cmp(rat) == 0
	case json.Number:
		rat, ok := new(big.Rat).SetString(string(target))
		return ok && value.Cmp(rat) == 0
	default:
		return false
	}
}

func structuredBound(schema map[string]any, key string, value int, minimum bool) bool {
	bound, exists := schema[key].(float64)
	return !exists || minimum && float64(value) >= bound || !minimum && float64(value) <= bound
}
