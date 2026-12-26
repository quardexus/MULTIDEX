// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// Contracts is the manifest's api list. The runtime selects the newest
// supported Multidex standard in the list (currently 1.1 over 1.0). The list
// reserves separate complete declarations for future standards, not application
// releases.
type Contracts struct {
	*Declaration
}

func NewContracts(declaration *Declaration) *Contracts {
	if declaration == nil {
		return nil
	}
	return &Contracts{Declaration: declaration}
}

func (c *Contracts) Current() *Declaration {
	if c == nil {
		return nil
	}
	return c.Declaration
}

// Clone copies the declaration with everything it refers to.
func (c *Contracts) Clone() *Contracts {
	if c == nil || c.Declaration == nil {
		return nil
	}
	out := *c.Declaration
	out.Console = out.Console.Clone()
	out.Tools = slices.Clone(out.Tools)
	for i := range out.Tools {
		tool := &out.Tools[i]
		tool.Input, tool.Output = cloneObject(tool.Input), cloneObject(tool.Output)
		tool.Errors, tool.Examples = slices.Clone(tool.Errors), slices.Clone(tool.Examples)
		for j := range tool.Examples {
			example := &tool.Examples[j]
			example.Args, example.Result = cloneValue(example.Args), cloneValue(example.Result)
		}
	}
	out.Skills = slices.Clone(out.Skills)
	for i := range out.Skills {
		skill := &out.Skills[i]
		skill.Input, skill.Output, skill.Result = cloneObject(skill.Input), cloneObject(skill.Output), cloneValue(skill.Result)
		skill.Steps = slices.Clone(skill.Steps)
		for j := range skill.Steps {
			skill.Steps[j].Args = cloneObject(skill.Steps[j].Args)
		}
	}
	out.Events = slices.Clone(out.Events)
	for i := range out.Events {
		out.Events[i].Payload = cloneObject(out.Events[i].Payload)
		out.Events[i].Affects = slices.Clone(out.Events[i].Affects)
	}
	out.Uses = slices.Clone(out.Uses)
	for i := range out.Uses {
		out.Uses[i].Tools = slices.Clone(out.Uses[i].Tools)
	}
	return &Contracts{Declaration: &out}
}

func (c *ConsoleContract) Clone() *ConsoleContract {
	if c == nil {
		return nil
	}
	out := *c
	out.Features = slices.Clone(out.Features)
	return &out
}

func cloneObject(object map[string]interface{}) map[string]interface{} {
	if object == nil {
		return nil
	}
	out := make(map[string]interface{}, len(object))
	for key, value := range object {
		out[key] = cloneValue(value)
	}
	return out
}

func cloneValue(value interface{}) interface{} {
	switch value := value.(type) {
	case map[string]interface{}:
		return cloneObject(value)
	case []interface{}:
		out := slices.Clone(value)
		for i := range out {
			out[i] = cloneValue(out[i])
		}
		return out
	}
	return value
}

func (c Contracts) MarshalJSON() ([]byte, error) {
	if c.Declaration == nil {
		return nil, fmt.Errorf("api must contain a complete declaration")
	}
	return json.Marshal([]*Declaration{c.Declaration})
}

func (c *Contracts) UnmarshalJSON(raw []byte) error {
	if len(raw) > MaxDeclarationBytes {
		return invalid("schema_too_large", "$", "API declarations exceed %d bytes", MaxDeclarationBytes)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("api must be a non-empty list of complete declarations")
	}
	var declaration Declaration
	if raw[0] == '[' {
		var entries []json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil {
			return err
		}
		if len(entries) == 0 {
			return invalid("unsupported_version", "$", "api must be a non-empty list of complete declarations")
		}
		if len(entries) > 2 {
			return invalid("unsupported_version", "$", "api currently supports at most versions %s and %s", StandardVersion, StandardVersion1_1)
		}
		seenVersions := make(map[string]bool, len(entries))
		var chosen *Declaration
		for _, entry := range entries {
			var candidate Declaration
			if err := json.Unmarshal(entry, &candidate); err != nil {
				return err
			}
			ver := candidate.Version
			if ver == "1" {
				ver = StandardVersion
			}
			if ver != "" && !IsSupportedVersion(ver) {
				return invalid("unsupported_version", "$.version", "unsupported Multidex standard version %q", candidate.Version)
			}
			if len(entries) > 1 && !IsSupportedVersion(ver) {
				return invalid("unsupported_version", "$.version", "unsupported Multidex standard version %q", candidate.Version)
			}
			if seenVersions[ver] {
				return invalid("unsupported_version", "$", "duplicate Multidex standard version %q in api list", ver)
			}
			seenVersions[ver] = true
			if chosen == nil || ver == StandardVersion1_1 {
				copyDecl := candidate
				chosen = &copyDecl
			}
		}
		c.Declaration = chosen
		return nil
	}
	if err := json.Unmarshal(raw, &declaration); err != nil {
		return err
	}
	if declaration.Version == StandardVersion1_1 {
		return invalid("unsupported_version", "$", "Multidex 1.1 declarations must use the api list")
	}
	c.Declaration = &declaration
	return nil
}

// Read the original object/schema form without rewriting signed installed
// manifests. Every newly serialized declaration uses version, never schema.
func (d *Declaration) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return fmt.Errorf("API declaration cannot be null")
	}
	type declarationJSON Declaration
	var wire struct {
		declarationJSON
		Schema *int `json:"schema"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if _, legacy := fields["schema"]; legacy {
		if _, exists := fields["version"]; exists {
			return invalid("conflicting_version", "$.version", "use version without the legacy schema field")
		}
		if wire.Schema != nil {
			if *wire.Schema != 1 {
				return invalid("unsupported_version", "$.schema", "unsupported legacy schema %d", *wire.Schema)
			}
			wire.Version = StandardVersion
		}
	}
	*d = Declaration(wire.declarationJSON)
	return nil
}

func ValidateContracts(app string, in *Contracts) (*Contracts, []Warning, error) {
	if in != nil && in.Current() == nil {
		return nil, nil, invalid("unsupported_version", "$", "api must contain a complete declaration")
	}
	declaration, warnings, err := Validate(app, in.Current())
	return NewContracts(declaration), warnings, err
}
