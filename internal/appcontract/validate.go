// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
)

var (
	allowedSchemaKeywords = map[string]bool{
		"type": true, "properties": true, "required": true, "items": true,
		"enum": true, "const": true, "description": true, "default": true,
		"minimum": true, "maximum": true, "minLength": true, "maxLength": true,
		"minItems": true, "maxItems": true, "pattern": true,
		"additionalProperties": true,
	}
	validSchemaTypes = map[string]bool{
		"object": true, "string": true, "number": true, "integer": true,
		"boolean": true, "array": true, "null": true,
	}
)

// Validate clones, defaults and validates a declaration. The input is never
// mutated. Bad examples are removed and returned as warnings.
func Validate(app string, in *Declaration) (*Declaration, []Warning, error) {
	if in == nil {
		return nil, nil, nil
	}
	out, err := cloneDeclaration(in)
	if err != nil {
		return nil, nil, err
	}
	// Normalize only the working copy; signed manifest bytes remain untouched.
	if out.Version == "1" {
		out.Version = StandardVersion
	}
	if err := validateDeclarationHeader(app, out); err != nil {
		return nil, nil, err
	}
	if err := validateDeclarationLimits(out); err != nil {
		return nil, nil, err
	}

	toolNames, readTools, warnings, err := validateTools(out.Tools, out.Transport)
	if err != nil {
		return nil, nil, err
	}

	if err := validateEvents(out.Events, readTools); err != nil {
		return nil, nil, err
	}

	exactUses, err := validateUses(out.Uses)
	if err != nil {
		return nil, nil, err
	}

	if err := validateSkills(app, out.Skills, toolNames, exactUses); err != nil {
		return nil, nil, err
	}
	return out, warnings, nil
}

// ValidateSchema validates the strict mdx/1 subset.
func ValidateSchema(schema map[string]interface{}, path string) error {
	if schema == nil {
		return invalid("unsupported_schema", path, "schema must be an object")
	}
	raw, err := json.Marshal(schema)
	if err != nil || len(raw) > MaxSchemaBytes {
		return invalid("schema_too_large", path, "schema exceeds %d bytes", MaxSchemaBytes)
	}
	return validateSchemaNode(schema, path, 1)
}

func validateSchemaNode(schema map[string]interface{}, path string, depth int) error {
	if depth > MaxSchemaDepth {
		return invalid("schema_too_deep", path, "schema nesting exceeds depth %d", MaxSchemaDepth)
	}
	for key := range schema {
		if !allowedSchemaKeywords[key] {
			return invalid("schema_forbidden_keyword:"+key, path+"."+key, "schema keyword %q is not in mdx/1", key)
		}
	}
	rawType, ok := schema["type"]
	if !ok {
		return invalid("unsupported_schema", path+".type", "type is required")
	}
	typ, ok := rawType.(string)
	if !ok || !validSchemaTypes[typ] {
		return invalid("unsupported_schema", path+".type", "unsupported schema type")
	}
	if description, ok := schema["description"]; ok {
		if _, ok := description.(string); !ok {
			return invalid("unsupported_schema", path+".description", "description must be a string")
		}
	}
	if enum, ok := schema["enum"]; ok {
		values, ok := enum.([]interface{})
		if !ok || len(values) > 64 {
			return invalid("unsupported_schema", path+".enum", "enum must be an array of at most 64 values")
		}
	}
	if pattern, ok := schema["pattern"]; ok {
		text, ok := pattern.(string)
		if !ok {
			return invalid("unsupported_schema", path+".pattern", "pattern must be a string")
		}
		if _, err := regexp.Compile(text); err != nil {
			return invalid("unsupported_schema", path+".pattern", "pattern is not valid RE2: %v", err)
		}
	}
	for _, key := range []string{"minimum", "maximum"} {
		if value, ok := schema[key]; ok && !isNumber(value) {
			return invalid("unsupported_schema", path+"."+key, "%s must be a number", key)
		}
	}
	for _, key := range []string{"minLength", "maxLength", "minItems", "maxItems"} {
		if value, ok := schema[key]; ok && !isNonNegativeInteger(value) {
			return invalid("unsupported_schema", path+"."+key, "%s must be a non-negative integer", key)
		}
	}
	if value, ok := schema["additionalProperties"]; ok {
		if _, ok := value.(bool); !ok {
			return invalid("unsupported_schema", path+".additionalProperties", "additionalProperties must be boolean")
		}
	}
	switch typ {
	case "object":
		if raw, ok := schema["properties"]; ok {
			properties, ok := raw.(map[string]interface{})
			if !ok {
				return invalid("unsupported_schema", path+".properties", "properties must be an object")
			}
			if len(properties) > 32 {
				return invalid("too_many_properties", path+".properties", "at most 32 properties are allowed")
			}
			names := make([]string, 0, len(properties))
			for name := range properties {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				child, ok := properties[name].(map[string]interface{})
				if !ok {
					return invalid("unsupported_schema", path+".properties."+name, "property schema must be an object")
				}
				if err := validateSchemaNode(child, path+".properties."+name, depth+1); err != nil {
					return err
				}
			}
		}
		if raw, ok := schema["required"]; ok {
			required, ok := raw.([]interface{})
			if !ok {
				return invalid("unsupported_schema", path+".required", "required must be an array")
			}
			for i, item := range required {
				if _, ok := item.(string); !ok {
					return invalid("unsupported_schema", fmt.Sprintf("%s.required[%d]", path, i), "required entries must be strings")
				}
			}
		}
	case "array":
		raw, ok := schema["items"]
		if !ok {
			return invalid("unsupported_schema", path+".items", "array schema requires items")
		}
		child, ok := raw.(map[string]interface{})
		if !ok {
			return invalid("unsupported_schema", path+".items", "items must be one schema object")
		}
		if err := validateSchemaNode(child, path+".items", depth+1); err != nil {
			return err
		}
	}
	if value, ok := schema["default"]; ok {
		if _, err := validateValue(schema, value, "$", false); err != nil {
			return invalid("bad_default", path+".default", "%s", err.Error())
		}
	}
	return nil
}

// ApplyDefaultsAndValidate clones a JSON-like value, applies property defaults
// and validates it against a previously validated mdx/1 schema.
func ApplyDefaultsAndValidate(schema map[string]interface{}, value interface{}) (interface{}, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, invalid("invalid_args", "$", "arguments are not JSON encodable")
	}
	var cloned interface{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&cloned); err != nil {
		return nil, invalid("invalid_args", "$", "arguments are not valid JSON")
	}
	return validateValue(schema, cloned, "$", true)
}

func validateValue(schema map[string]interface{}, value interface{}, path string, defaults bool) (interface{}, error) {
	typ, _ := schema["type"].(string)
	switch typ {
	case "object":
		object, ok := value.(map[string]interface{})
		if !ok {
			return nil, invalid("invalid_args", path, "expected object")
		}
		properties, _ := schema["properties"].(map[string]interface{})
		if defaults {
			for name, raw := range properties {
				child, _ := raw.(map[string]interface{})
				if _, exists := object[name]; !exists {
					if def, ok := child["default"]; ok {
						object[name] = cloneJSON(def)
					}
				}
			}
		}
		required, _ := schema["required"].([]interface{})
		for _, raw := range required {
			name, _ := raw.(string)
			if _, ok := object[name]; !ok {
				return nil, invalid("invalid_args", path+"."+name, "required property is missing")
			}
		}
		if allowed, exists := schema["additionalProperties"].(bool); exists && !allowed {
			for name := range object {
				if _, ok := properties[name]; !ok {
					return nil, invalid("invalid_args", path+"."+name, "additional property is not allowed")
				}
			}
		}
		for name, raw := range properties {
			current, exists := object[name]
			if !exists {
				continue
			}
			child, _ := raw.(map[string]interface{})
			normalized, err := validateValue(child, current, path+"."+name, defaults)
			if err != nil {
				return nil, err
			}
			object[name] = normalized
		}
	case "array":
		items, ok := value.([]interface{})
		if !ok {
			return nil, invalid("invalid_args", path, "expected array")
		}
		if min, ok := integerKeyword(schema["minItems"]); ok && len(items) < min {
			return nil, invalid("invalid_args", path, "array has fewer than %d items", min)
		}
		if max, ok := integerKeyword(schema["maxItems"]); ok && len(items) > max {
			return nil, invalid("invalid_args", path, "array has more than %d items", max)
		}
		child, _ := schema["items"].(map[string]interface{})
		for i := range items {
			normalized, err := validateValue(child, items[i], fmt.Sprintf("%s[%d]", path, i), defaults)
			if err != nil {
				return nil, err
			}
			items[i] = normalized
		}
		value = items
	case "string":
		text, ok := value.(string)
		if !ok {
			return nil, invalid("invalid_args", path, "expected string")
		}
		n := len([]rune(text))
		if min, ok := integerKeyword(schema["minLength"]); ok && n < min {
			return nil, invalid("invalid_args", path, "string is shorter than %d characters", min)
		}
		if max, ok := integerKeyword(schema["maxLength"]); ok && n > max {
			return nil, invalid("invalid_args", path, "string is longer than %d characters", max)
		}
		if pattern, ok := schema["pattern"].(string); ok {
			matched, _ := regexp.MatchString(pattern, text)
			if !matched {
				return nil, invalid("invalid_args", path, "string does not match pattern")
			}
		}
	case "number":
		if !isNumber(value) {
			return nil, invalid("invalid_args", path, "expected number")
		}
	case "integer":
		number, ok := numericValue(value)
		if !ok || math.Trunc(number) != number {
			return nil, invalid("invalid_args", path, "expected integer")
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return nil, invalid("invalid_args", path, "expected boolean")
		}
	case "null":
		if value != nil {
			return nil, invalid("invalid_args", path, "expected null")
		}
	}
	if enum, ok := schema["enum"].([]interface{}); ok {
		found := false
		for _, candidate := range enum {
			if jsonEqual(candidate, value) {
				found = true
				break
			}
		}
		if !found {
			return nil, invalid("invalid_args", path, "value is not in enum")
		}
	}
	if constant, ok := schema["const"]; ok && !jsonEqual(constant, value) {
		return nil, invalid("invalid_args", path, "value does not equal const")
	}
	if number, ok := numericValue(value); ok {
		if minimum, ok := numericValue(schema["minimum"]); ok && number < minimum {
			return nil, invalid("invalid_args", path, "number is below minimum")
		}
		if maximum, ok := numericValue(schema["maximum"]); ok && number > maximum {
			return nil, invalid("invalid_args", path, "number is above maximum")
		}
	}
	return value, nil
}

func invalid(code, path, format string, args ...interface{}) *ValidationError {
	return &ValidationError{Code: code, SchemaPath: path, Message: fmt.Sprintf(format, args...)}
}

func numericValue(value interface{}) (float64, bool) {
	switch n := value.(type) {
	case json.Number:
		value, err := n.Float64()
		return value, err == nil
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	default:
		return 0, false
	}
}

func isNumber(value interface{}) bool {
	_, ok := numericValue(value)
	return ok
}

func integerKeyword(value interface{}) (int, bool) {
	number, ok := numericValue(value)
	if !ok || number < 0 || math.Trunc(number) != number || number > math.MaxInt {
		return 0, false
	}
	return int(number), true
}

func isNonNegativeInteger(value interface{}) bool {
	_, ok := integerKeyword(value)
	return ok
}

func cloneJSON(value interface{}) interface{} {
	raw, _ := json.Marshal(value)
	var cloned interface{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&cloned)
	return cloned
}

func jsonEqual(a, b interface{}) bool {
	normalize := func(value interface{}) interface{} {
		raw, _ := json.Marshal(value)
		var out interface{}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		_ = dec.Decode(&out)
		return out
	}
	return reflect.DeepEqual(normalize(a), normalize(b))
}
