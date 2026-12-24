// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"fmt"
	"strings"
)

func validateTools(tools []Tool, transport string) (map[string]bool, map[string]bool, []Warning, error) {
	var warnings []Warning
	toolNames := map[string]bool{}
	readTools := map[string]bool{}
	for i := range tools {
		tool := &tools[i]
		path := fmt.Sprintf("$.tools[%d]", i)
		if !memberNameRE.MatchString(tool.Name) {
			return nil, nil, nil, invalid("bad_name", path+".name", "invalid tool name %q", tool.Name)
		}
		if toolNames[tool.Name] {
			return nil, nil, nil, invalid("duplicate_name", path+".name", "duplicate tool %q", tool.Name)
		}
		toolNames[tool.Name] = true
		if len([]rune(tool.Title)) > 64 {
			return nil, nil, nil, invalid("bad_title", path+".title", "title exceeds 64 characters")
		}
		if n := len([]rune(strings.TrimSpace(tool.Description))); n < 8 || n > 512 {
			return nil, nil, nil, invalid("missing_description", path+".description", "description must contain 8..512 characters")
		}
		switch tool.SideEffects {
		case "read":
			readTools[tool.Name] = true
		case "write", "destructive":
		default:
			return nil, nil, nil, invalid("missing_side_effects", path+".side_effects", "side_effects must be read, write or destructive")
		}
		if tool.SideEffects == "destructive" {
			if strings.TrimSpace(tool.Consequence) == "" {
				return nil, nil, nil, invalid("missing_consequence", path+".consequence", "destructive tools require a consequence")
			}
		}
		if len([]rune(tool.Consequence)) > 200 {
			return nil, nil, nil, invalid("bad_consequence", path+".consequence", "consequence exceeds 200 characters")
		}
		if tool.TimeoutMS == 0 {
			tool.TimeoutMS = DefaultToolTimeoutMS
		}
		if tool.TimeoutMS < MinTimeoutMS || tool.TimeoutMS > MaxToolTimeoutMS {
			return nil, nil, nil, invalid("bad_timeout", path+".timeout_ms", "timeout_ms must be %d..%d", MinTimeoutMS, MaxToolTimeoutMS)
		}
		if tool.Transport == "" {
			tool.Transport = transport
		}
		if tool.Transport != "frame" && tool.Transport != "http" {
			return nil, nil, nil, invalid("bad_transport", path+".transport", "transport must be frame or http")
		}
		if tool.Transport != transport {
			return nil, nil, nil, invalid("bad_transport", path+".transport", "mixed transports are not supported in mdx/1")
		}
		if err := ValidateSchema(tool.Input, path+".input"); err != nil {
			return nil, nil, nil, err
		}
		if tool.Input["type"] != "object" {
			return nil, nil, nil, invalid("bad_schema", path+".input", "tool input must be an object")
		}
		if err := ValidateSchema(tool.Output, path+".output"); err != nil {
			return nil, nil, nil, err
		}
		validExamples := make([]Example, 0, len(tool.Examples))
		if len(tool.Examples) > 3 {
			return nil, nil, nil, invalid("too_many_examples", path+".examples", "at most 3 examples are allowed")
		}
		for j, example := range tool.Examples {
			if _, err := ApplyDefaultsAndValidate(tool.Input, example.Args); err != nil {
				warnings = append(warnings, Warning{
					Code: "bad_example", Message: err.Error(),
					SchemaPath: fmt.Sprintf("%s.examples[%d].args", path, j),
				})
				continue
			}
			validExamples = append(validExamples, example)
		}
		tool.Examples = validExamples
		for j, declared := range tool.Errors {
			if !errorCodeRE.MatchString(declared.Code) {
				return nil, nil, nil, invalid("bad_error_code", fmt.Sprintf("%s.errors[%d].code", path, j), "invalid error code")
			}
			if len([]rune(declared.When)) > 200 {
				return nil, nil, nil, invalid("bad_error_text", fmt.Sprintf("%s.errors[%d].when", path, j), "error condition exceeds 200 characters")
			}
		}
	}
	return toolNames, readTools, warnings, nil
}
