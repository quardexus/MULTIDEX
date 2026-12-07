// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package appcontract defines the signed MDX application capability
// declaration owned by Multidex.
package appcontract

import "fmt"

const (
	StandardVersion       = "1.0"
	MaxTools              = 32
	MaxSkills             = 16
	MaxSkillSteps         = 16
	MaxEvents             = 16
	MaxUses               = 64
	MaxSchemaBytes        = 8 << 10
	MaxSchemaDepth        = 100
	MaxDeclarationBytes   = 64 << 10
	MinTimeoutMS          = 100
	DefaultToolTimeoutMS  = 10000
	MaxToolTimeoutMS      = 60 * 60 * 1000
	DefaultSkillTimeoutMS = 5 * 60 * 1000
	MaxSkillTimeoutMS     = 60 * 60 * 1000
)

// Declaration describes an application's capabilities in one version of the
// Multidex standard. Version is not the application package version.
type Declaration struct {
	Version     string  `json:"version"`
	Transport   string  `json:"transport"`
	HTTPBase    string  `json:"http_base,omitempty"`
	StartOnCall bool    `json:"start_on_call,omitempty"`
	Background  bool    `json:"background,omitempty"`
	Skill       string  `json:"skill,omitempty"`
	Tools       []Tool  `json:"tools"`
	Skills      []Skill `json:"skills,omitempty"`
	Events      []Event `json:"events,omitempty"`
	Uses        []Use   `json:"uses,omitempty"`
}

type Tool struct {
	Name          string                 `json:"name"`
	Title         string                 `json:"title,omitempty"`
	Description   string                 `json:"description"`
	Input         map[string]interface{} `json:"input"`
	Output        map[string]interface{} `json:"output"`
	SideEffects   string                 `json:"side_effects"`
	Idempotent    bool                   `json:"idempotent,omitempty"`
	Confirm       bool                   `json:"confirm,omitempty"`
	RequireGrant  bool                   `json:"require_grant,omitempty"`
	DryRun        bool                   `json:"dry_run,omitempty"`
	Deterministic bool                   `json:"deterministic,omitempty"`
	TimeoutMS     int                    `json:"timeout_ms,omitempty"`
	Transport     string                 `json:"transport,omitempty"`
	Consequence   string                 `json:"consequence,omitempty"`
	Since         string                 `json:"since,omitempty"`
	Deprecated    bool                   `json:"deprecated,omitempty"`
	LongRunning   bool                   `json:"long_running,omitempty"`
	Errors        []ToolError            `json:"errors,omitempty"`
	Examples      []Example              `json:"examples,omitempty"`
}

type ToolError struct {
	Code string `json:"code"`
	When string `json:"when,omitempty"`
}

type Example struct {
	Args   interface{} `json:"args"`
	Result interface{} `json:"result,omitempty"`
}

// Skill is a Multidex-executed composition of public MDX capabilities.
// A step's target may be a module of any semantic type (app, tool, or skill);
// module type is presentation metadata and never limits capability use.
type Skill struct {
	Name         string                 `json:"name"`
	Title        string                 `json:"title,omitempty"`
	Description  string                 `json:"description"`
	Input        map[string]interface{} `json:"input"`
	Output       map[string]interface{} `json:"output"`
	SideEffects  string                 `json:"side_effects"`
	Confirm      bool                   `json:"confirm,omitempty"`
	RequireGrant bool                   `json:"require_grant,omitempty"`
	TimeoutMS    int                    `json:"timeout_ms,omitempty"`
	Consequence  string                 `json:"consequence,omitempty"`
	Steps        []SkillStep            `json:"steps"`
	// Result is a safe data template. {"$from":"$steps.lookup.result"}
	// references the input or a completed step; other JSON values are literal.
	// When omitted, the last step result is returned.
	Result     interface{} `json:"result,omitempty"`
	Since      string      `json:"since,omitempty"`
	Deprecated bool        `json:"deprecated,omitempty"`
}

type SkillStep struct {
	ID         string                 `json:"id"`
	App        string                 `json:"app"`
	Capability string                 `json:"capability"`
	Args       map[string]interface{} `json:"args,omitempty"`
}

type Event struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Payload     map[string]interface{} `json:"payload"`
	Affects     []string               `json:"affects,omitempty"`
	Exportable  bool                   `json:"exportable,omitempty"`
}

type Use struct {
	App   string   `json:"app"`
	Tools []string `json:"tools"`
	Why   string   `json:"why"`
	Cap   string   `json:"cap,omitempty"`
}

// ValidationError is stable machine-readable feedback for the builder and UI.
type ValidationError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	SchemaPath string `json:"schema_path,omitempty"`
}

func (e *ValidationError) Error() string {
	if e.SchemaPath == "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("%s at %s: %s", e.Code, e.SchemaPath, e.Message)
}

// Warning is non-fatal contract feedback, such as an invalid example removed
// from an otherwise valid declaration.
type Warning struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	SchemaPath string `json:"schema_path,omitempty"`
}
