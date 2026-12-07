// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// Contracts is the manifest's api list. There is currently one Multidex
// standard, so the runtime resolves exactly one declaration. The list reserves
// separate complete declarations for future standards, not application releases.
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
		// Never silently choose a contract, merge different standards, or ignore
		// unknown versions. Selection expands when Multidex implements v2.
		if len(entries) != 1 {
			return invalid("unsupported_version", "$", "api currently requires exactly one contract for Multidex standard version %s", StandardVersion)
		}
		raw = entries[0]
	}
	if err := json.Unmarshal(raw, &declaration); err != nil {
		return err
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
