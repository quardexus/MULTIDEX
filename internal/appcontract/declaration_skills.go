// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appcontract

import (
	"fmt"
	"strings"
)

func validateSkills(app string, skills []Skill, toolNames, exactUses map[string]bool) error {
	skillNames := map[string]bool{}
	for i := range skills {
		skill := &skills[i]
		path := fmt.Sprintf("$.skills[%d]", i)
		if !memberNameRE.MatchString(skill.Name) {
			return invalid("bad_name", path+".name", "invalid skill name %q", skill.Name)
		}
		if toolNames[skill.Name] || skillNames[skill.Name] {
			return invalid("duplicate_name", path+".name", "capability name %q is already declared", skill.Name)
		}
		skillNames[skill.Name] = true
	}
	for i := range skills {
		skill := &skills[i]
		path := fmt.Sprintf("$.skills[%d]", i)
		if len([]rune(skill.Title)) > 64 {
			return invalid("bad_title", path+".title", "title exceeds 64 characters")
		}
		if n := len([]rune(strings.TrimSpace(skill.Description))); n < 8 || n > 512 {
			return invalid("missing_description", path+".description", "description must contain 8..512 characters")
		}
		switch skill.SideEffects {
		case "read", "write", "destructive":
		default:
			return invalid("missing_side_effects", path+".side_effects", "side_effects must be read, write or destructive")
		}
		if skill.SideEffects == "destructive" && strings.TrimSpace(skill.Consequence) == "" {
			return invalid("missing_consequence", path+".consequence", "destructive skills require a consequence")
		}
		if len([]rune(skill.Consequence)) > 200 {
			return invalid("bad_consequence", path+".consequence", "consequence exceeds 200 characters")
		}
		if skill.TimeoutMS == 0 {
			skill.TimeoutMS = DefaultSkillTimeoutMS
		}
		if skill.TimeoutMS < MinTimeoutMS || skill.TimeoutMS > MaxSkillTimeoutMS {
			return invalid("bad_timeout", path+".timeout_ms", "timeout_ms must be %d..%d", MinTimeoutMS, MaxSkillTimeoutMS)
		}
		if err := ValidateSchema(skill.Input, path+".input"); err != nil {
			return err
		}
		if skill.Input["type"] != "object" {
			return invalid("unsupported_schema", path+".input.type", "skill input must be an object")
		}
		if err := ValidateSchema(skill.Output, path+".output"); err != nil {
			return err
		}
		if len(skill.Steps) == 0 || len(skill.Steps) > MaxSkillSteps {
			return invalid("bad_skill_steps", path+".steps", "skills require 1..%d sequential steps", MaxSkillSteps)
		}
		previousSteps := map[string]bool{}
		for j := range skill.Steps {
			step := &skill.Steps[j]
			stepPath := fmt.Sprintf("%s.steps[%d]", path, j)
			if !memberNameRE.MatchString(step.ID) {
				return invalid("bad_name", stepPath+".id", "invalid step id %q", step.ID)
			}
			if previousSteps[step.ID] {
				return invalid("duplicate_name", stepPath+".id", "duplicate step id %q", step.ID)
			}
			if !appNameRE.MatchString(step.App) {
				return invalid("bad_name", stepPath+".app", "invalid target application %q", step.App)
			}
			if !memberNameRE.MatchString(step.Capability) {
				return invalid("bad_name", stepPath+".capability", "invalid capability name %q", step.Capability)
			}
			if step.App == app {
				if !toolNames[step.Capability] && !skillNames[step.Capability] {
					return invalid("unknown_capability", stepPath+".capability", "same-module capability %q is not declared", step.Capability)
				}
			} else if !exactUses[step.App+"\x00"+step.Capability] {
				return invalid("undeclared_skill_use", stepPath, "skill step %s.%s requires an exact api.uses declaration", step.App, step.Capability)
			}
			if step.Args == nil {
				step.Args = map[string]interface{}{}
			}
			if err := validateSkillTemplate(step.Args, stepPath+".args", previousSteps); err != nil {
				return err
			}
			previousSteps[step.ID] = true
		}
		if skill.Result != nil {
			if err := validateSkillTemplate(skill.Result, path+".result", previousSteps); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSkillTemplate(value interface{}, path string, availableSteps map[string]bool) error {
	switch current := value.(type) {
	case map[string]interface{}:
		if len(current) == 1 {
			if raw, ok := current["$from"]; ok {
				ref, ok := raw.(string)
				if !ok || !templateRefRE.MatchString(ref) {
					return invalid("bad_skill_reference", path+".$from", "skill references must use $input or $steps.<id>.result")
				}
				match := templateRefRE.FindStringSubmatch(ref)
				if len(match) > 1 && match[1] != "" && !availableSteps[match[1]] {
					return invalid("bad_skill_reference", path+".$from", "step %q is not available at this point", match[1])
				}
				return nil
			}
		}
		for key, child := range current {
			if err := validateSkillTemplate(child, path+"."+key, availableSteps); err != nil {
				return err
			}
		}
	case []interface{}:
		for i, child := range current {
			if err := validateSkillTemplate(child, fmt.Sprintf("%s[%d]", path, i), availableSteps); err != nil {
				return err
			}
		}
	}
	return nil
}
