// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
)

// CheckCompatible rejects contract changes that would make an already
// published name mean something incompatible. A changed schema is treated
// conservatively as breaking; publishers can retain the old name and add a
// new versioned tool/event.
func CheckCompatible(previous, next *Declaration) error {
	if previous == nil {
		return nil
	}
	if next == nil {
		if len(previous.Tools) > 0 {
			return fmt.Errorf("breaking_api_removed: published tools cannot be removed with the api declaration")
		}
		if len(previous.Skills) > 0 {
			return fmt.Errorf("breaking_api_removed: published skills cannot be removed with the api declaration")
		}
		if len(previous.Events) > 0 {
			return fmt.Errorf("breaking_api_removed: published events cannot be removed with the api declaration")
		}
		return nil
	}
	if previous.Console != nil && previous.Console.Supported {
		if next.Console == nil || !next.Console.Supported {
			return fmt.Errorf("breaking_console_removed: published console support cannot be removed")
		}
	}
	nextTools := make(map[string]Tool, len(next.Tools))
	for _, tool := range next.Tools {
		nextTools[tool.Name] = tool
	}
	for _, old := range previous.Tools {
		current, ok := nextTools[old.Name]
		if !ok {
			return fmt.Errorf("breaking_tool_removed: tool %q was removed", old.Name)
		}
		if effectRank(current.SideEffects) > effectRank(old.SideEffects) {
			return fmt.Errorf("breaking_side_effects: tool %q became more dangerous", old.Name)
		}
		if !schemaAcceptsAll(current.Input, old.Input) {
			return fmt.Errorf("breaking_input: tool %q narrowed its input schema", old.Name)
		}
		if !schemaAcceptsAll(old.Output, current.Output) {
			return fmt.Errorf("breaking_output: tool %q can return values rejected by the previous output schema", old.Name)
		}
	}
	nextSkills := make(map[string]Skill, len(next.Skills))
	for _, skill := range next.Skills {
		nextSkills[skill.Name] = skill
	}
	for _, old := range previous.Skills {
		current, ok := nextSkills[old.Name]
		if !ok {
			return fmt.Errorf("breaking_skill_removed: skill %q was removed", old.Name)
		}
		if effectRank(current.SideEffects) > effectRank(old.SideEffects) {
			return fmt.Errorf("breaking_side_effects: skill %q became more dangerous", old.Name)
		}
		if !schemaAcceptsAll(current.Input, old.Input) {
			return fmt.Errorf("breaking_input: skill %q narrowed its input schema", old.Name)
		}
		if !schemaAcceptsAll(old.Output, current.Output) {
			return fmt.Errorf("breaking_output: skill %q can return values rejected by the previous output schema", old.Name)
		}
		if (!reflect.DeepEqual(old.Steps, current.Steps) || !reflect.DeepEqual(old.Result, current.Result)) && !readSkillBindingEdit(old, current) {
			return fmt.Errorf("breaking_skill_workflow: skill %q changed its execution graph; publish a versioned name", old.Name)
		}
	}
	nextEvents := make(map[string]Event, len(next.Events))
	for _, event := range next.Events {
		nextEvents[event.Name] = event
	}
	for _, old := range previous.Events {
		current, ok := nextEvents[old.Name]
		if !ok {
			return fmt.Errorf("breaking_event_removed: event %q was removed", old.Name)
		}
		if !schemaAcceptsAll(old.Payload, current.Payload) {
			return fmt.Errorf("breaking_event_payload: event %q can emit values rejected by the previous payload schema", old.Name)
		}
		if !containsAll(current.Affects, old.Affects) {
			return fmt.Errorf("breaking_event_affects: event %q removed an affected read tool", old.Name)
		}
	}
	return nil
}

// Read-only argument/result bindings are implementation details that may need
// repair. Keep the ordered calls fixed; the public schemas and effects are
// checked above. This does not claim semantic equivalence of the returned data.
func readSkillBindingEdit(old, current Skill) bool {
	if old.SideEffects != "read" || current.SideEffects != "read" || len(old.Steps) != len(current.Steps) {
		return false
	}
	for i, step := range old.Steps {
		next := current.Steps[i]
		if step.ID != next.ID || step.App != next.App || step.Capability != next.Capability {
			return false
		}
	}
	return true
}

func effectRank(effect string) int {
	switch effect {
	case "read":
		return 0
	case "write":
		return 1
	default:
		return 2
	}
}

// schemaAcceptsAll reports whether every value accepted by subset is also
// accepted by superset. It is intentionally conservative: when mdx/1 cannot
// prove compatibility (for example, two different regexes), the change is
// rejected instead of guessing.
func schemaAcceptsAll(superset, subset map[string]interface{}) bool {
	if superset == nil || subset == nil || superset["type"] != subset["type"] {
		return false
	}
	if !constraintSuperset(superset, subset, "const") ||
		!enumSuperset(superset["enum"], subset["enum"]) ||
		!lowerBoundSuperset(superset, subset, "minimum") ||
		!upperBoundSuperset(superset, subset, "maximum") ||
		!lowerBoundSuperset(superset, subset, "minLength") ||
		!upperBoundSuperset(superset, subset, "maxLength") ||
		!lowerBoundSuperset(superset, subset, "minItems") ||
		!upperBoundSuperset(superset, subset, "maxItems") {
		return false
	}
	if pattern, exists := superset["pattern"]; exists {
		if subsetPattern, ok := subset["pattern"]; !ok || pattern != subsetPattern {
			return false
		}
	}
	if superDefault, superHas := superset["default"]; superHas {
		subDefault, subHas := subset["default"]
		if !subHas || !reflect.DeepEqual(superDefault, subDefault) {
			return false
		}
	} else if _, subHas := subset["default"]; subHas {
		// Adding a default changes the normalized value for omitted input.
		return false
	}

	switch superset["type"] {
	case "array":
		superItems, superOK := schemaMap(superset["items"])
		subItems, subOK := schemaMap(subset["items"])
		return superOK && subOK && schemaAcceptsAll(superItems, subItems)
	case "object":
		return objectSchemaAcceptsAll(superset, subset)
	default:
		return true
	}
}

func objectSchemaAcceptsAll(superset, subset map[string]interface{}) bool {
	superRequired := stringSet(superset["required"])
	subRequired := stringSet(subset["required"])
	for name := range superRequired {
		if !subRequired[name] {
			return false
		}
	}
	superProps := schemaProperties(superset["properties"])
	subProps := schemaProperties(subset["properties"])
	superAdditional := additionalAllowed(superset)
	subAdditional := additionalAllowed(subset)
	if subAdditional && !superAdditional {
		return false
	}
	for name, subSchema := range subProps {
		superSchema, exists := superProps[name]
		if !exists {
			if !superAdditional {
				return false
			}
			continue
		}
		if !schemaAcceptsAll(superSchema, subSchema) {
			return false
		}
	}
	if subAdditional {
		for name := range superProps {
			if _, exists := subProps[name]; !exists {
				// The subset accepts an arbitrary value at this name while the
				// superset applies a schema, so compatibility is unprovable.
				return false
			}
		}
	}
	return true
}

func constraintSuperset(super, sub map[string]interface{}, key string) bool {
	superValue, superHas := super[key]
	subValue, subHas := sub[key]
	if !superHas {
		return true
	}
	return subHas && reflect.DeepEqual(superValue, subValue)
}

func enumSuperset(superRaw, subRaw interface{}) bool {
	super, superHas := interfaceSlice(superRaw)
	sub, subHas := interfaceSlice(subRaw)
	if !superHas {
		return true
	}
	if !subHas {
		return false
	}
	for _, candidate := range sub {
		found := false
		for _, allowed := range super {
			if reflect.DeepEqual(candidate, allowed) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func lowerBoundSuperset(super, sub map[string]interface{}, key string) bool {
	superValue, superHas := compatibilityNumber(super[key])
	if !superHas {
		return true
	}
	subValue, subHas := compatibilityNumber(sub[key])
	return subHas && superValue <= subValue
}

func upperBoundSuperset(super, sub map[string]interface{}, key string) bool {
	superValue, superHas := compatibilityNumber(super[key])
	if !superHas {
		return true
	}
	subValue, subHas := compatibilityNumber(sub[key])
	return subHas && superValue >= subValue
}

func compatibilityNumber(value interface{}) (float64, bool) {
	switch number := value.(type) {
	case int:
		return float64(number), true
	case int64:
		return float64(number), true
	case float64:
		return number, true
	case json.Number:
		parsed, err := strconv.ParseFloat(string(number), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func interfaceSlice(value interface{}) ([]interface{}, bool) {
	switch values := value.(type) {
	case []interface{}:
		return values, true
	case []string:
		out := make([]interface{}, len(values))
		for i := range values {
			out[i] = values[i]
		}
		return out, true
	default:
		return nil, false
	}
}

func schemaMap(value interface{}) (map[string]interface{}, bool) {
	out, ok := value.(map[string]interface{})
	return out, ok
}

func schemaProperties(value interface{}) map[string]map[string]interface{} {
	out := map[string]map[string]interface{}{}
	properties, ok := value.(map[string]interface{})
	if !ok {
		return out
	}
	for name, raw := range properties {
		if schema, ok := schemaMap(raw); ok {
			out[name] = schema
		}
	}
	return out
}

func stringSet(value interface{}) map[string]bool {
	out := map[string]bool{}
	switch values := value.(type) {
	case []interface{}:
		for _, raw := range values {
			if text, ok := raw.(string); ok {
				out[text] = true
			}
		}
	case []string:
		for _, text := range values {
			out[text] = true
		}
	}
	return out
}

func additionalAllowed(schema map[string]interface{}) bool {
	value, exists := schema["additionalProperties"]
	if !exists {
		return true
	}
	allowed, ok := value.(bool)
	return !ok || allowed
}

func containsAll(values, required []string) bool {
	set := map[string]bool{}
	for _, value := range values {
		set[value] = true
	}
	for _, value := range required {
		if !set[value] {
			return false
		}
	}
	return true
}
