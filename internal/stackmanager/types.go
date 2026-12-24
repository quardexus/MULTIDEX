// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package stackmanager owns the common environment catalogue and preparation
// contract used by the GUI, native developer tools and external MCP clients.
package stackmanager

import (
	"github.com/quardexus/dexus/dockerclient"
	"time"
)

const Schema = "mdx-stacks/1"
const ProviderContract = "mdx-stack-provider/1"

// Target includes architecture: a declaration for an OS alone never grants
// permission to launch an arbitrary binary built for that OS.
type Target struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
}

func (t Target) ID() string { return t.OS + "-" + t.Arch }

type Capability struct {
	Target     string `json:"target"`
	Build      string `json:"build"` // native, cross, remote or unavailable
	Run        bool   `json:"run"`
	ReasonCode string `json:"reason_code,omitempty"`
	Message    string `json:"message,omitempty"`
}

type Profile struct {
	ID              string       `json:"id"`
	Name            string       `json:"name"`
	Variant         string       `json:"variant,omitempty"`
	Backend         bool         `json:"backend"`
	RuntimeRequired bool         `json:"runtime_required"`
	Entrypoint      string       `json:"entrypoint"`
	Output          string       `json:"output"` // web, interpreted or binary
	Capabilities    []Capability `json:"capabilities"`
	Template        string       `json:"template"`
	Instructions    string       `json:"instructions"`
}

// Provider identity is namespaced. Registration never shadows built-in IDs.
// Implementation and verification are separate: only receipts can prove a
// concrete source/profile/toolchain/target combination was actually exercised.
type Provider struct {
	ID              string          `json:"id"`
	Version         string          `json:"version"`
	Contract        string          `json:"contract"`
	Name            string          `json:"name"`
	Builtin         bool            `json:"builtin"`
	Profiles        []Profile       `json:"profiles"`
	ExecutableNames []string        `json:"executable_names"`
	VersionArgs     []string        `json:"version_args"`
	VersionPattern  string          `json:"version_pattern"`
	Bootstrap       []string        `json:"bootstrap,omitempty"`
	Adapter         *Adapter        `json:"adapter,omitempty"`
	AllowedActions  []AllowedAction `json:"allowed_actions"`
}

// Custom adapters are executable code, not a purported sandbox. They run with
// the explicitly granted developer capability, using argv without a shell.
type Adapter struct {
	Executable string   `json:"executable"`
	SHA256     string   `json:"sha256"`
	Arguments  []string `json:"arguments,omitempty"`
}

type AllowedAction struct {
	Name       string `json:"name"`
	Allowed    bool   `json:"allowed"`
	ReasonCode string `json:"reason_code,omitempty"`
	Message    string `json:"message,omitempty"`
}

type ToolExecutable struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Version string `json:"version,omitempty"`
}

// NativeSDK is external OS toolchain evidence, never owned by a managed SDK.
// Files are named prerequisite checks, not a digest of the complete SDK tree.
type NativeSDK struct {
	Kind        string                    `json:"kind"`
	Target      string                    `json:"target"`
	Version     string                    `json:"version"`
	OSVersion   string                    `json:"os_version"`
	Tools       map[string]ToolExecutable `json:"tools"`
	Files       map[string]ToolExecutable `json:"files"`
	Environment map[string][]string       `json:"environment"`
}

type Environment struct {
	ID                string                    `json:"id"`
	ProviderID        string                    `json:"provider_id"`
	Version           string                    `json:"version"`
	Executable        string                    `json:"executable"`
	SHA256            string                    `json:"sha256"`
	Source            string                    `json:"source"` // system, managed or composite
	BaseEnvironmentID string                    `json:"base_environment_id,omitempty"`
	Tooling           *OwnedTooling             `json:"tooling,omitempty"`
	Target            string                    `json:"target"`
	Status            string                    `json:"status"` // ready, unavailable or invalid
	ReasonCode        string                    `json:"reason_code,omitempty"`
	Message           string                    `json:"message,omitempty"`
	InstalledAt       time.Time                 `json:"installed_at"`
	UsedBy            []string                  `json:"used_by"`
	AllowedActions    []AllowedAction           `json:"allowed_actions"`
	Tools             map[string]ToolExecutable `json:"tools,omitempty"`
	NativeSDK         *NativeSDK                `json:"native_sdk,omitempty"`
	RuntimeOnly       bool                      `json:"runtime_only,omitempty"`
}

// OwnedTooling owns only profile tools. The referenced PHP runtime remains in
// its original system/managed environment and is never moved or removed here.
type OwnedTooling struct {
	ProfileID     string `json:"profile_id"`
	Root          string `json:"root"`
	ReceiptSHA256 string `json:"receipt_sha256"`
}

type Preferences struct {
	Defaults map[string]string `json:"defaults"` // provider ID -> environment ID
	Usage    map[string]uint64 `json:"usage"`    // successful profile selections
}

type Catalog struct {
	ProviderPackages []InstalledProviderPackage `json:"provider_packages,omitempty"`
	Docker           *dockerclient.Environment  `json:"docker,omitempty"`
	Schema           string                     `json:"schema"`
	Revision         uint64                     `json:"revision"`
	HostTarget       string                     `json:"host_target"`
	Providers        []Provider                 `json:"providers"`
	Environments     []Environment              `json:"environments"`
	Preferences      Preferences                `json:"preferences"`
	Operations       []Operation                `json:"operations"`
	AllowedActions   []AllowedAction            `json:"allowed_actions"`
}

type Operation struct {
	ID            string       `json:"id"`
	RequestID     string       `json:"request_id"`
	Owner         string       `json:"-"`
	Action        string       `json:"action"`
	Origin        string       `json:"origin,omitempty"`
	Project       string       `json:"project,omitempty"`
	ProviderID    string       `json:"provider_id,omitempty"`
	EnvironmentID string       `json:"environment_id,omitempty"`
	State         string       `json:"state"`
	Phase         string       `json:"phase"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	Error         *Failure     `json:"error,omitempty"`
	Result        *Environment `json:"result,omitempty"`
	Progress      *Progress    `json:"progress,omitempty"`
	SideEffect    string       `json:"side_effect"` // none, committed or unknown
	Cancellable   bool         `json:"cancellable"`
	// Children have independent receipts and side effects, including when the
	// parent is cancelled before its own environment is activated.
	Children  []string      `json:"children,omitempty"`
	Bootstrap []Environment `json:"bootstrap,omitempty"`
}

type Progress struct {
	Completed int64  `json:"completed"`
	Total     *int64 `json:"total,omitempty"`
}

type Failure struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func (f *Failure) Error() string { return f.Message }

// SourceChoice is a project choice. There is deliberately no global omit
// preference; the zero value is include. ChoiceRef names a host-owned decision
// record, never a claim supplied by a package author.
type SourceChoice struct {
	Policy    string `json:"policy"`
	ChoiceRef string `json:"choice_ref,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type BuildSpec struct {
	Docker             *dockerclient.Environment `json:"docker,omitempty"`
	ID                 string                    `json:"id"`
	Revision           uint64                    `json:"revision"`
	Project            string                    `json:"project"`
	Backend            bool                      `json:"backend"`
	BaseRef            string                    `json:"base_ref,omitempty"`
	ProviderID         string                    `json:"provider_id"`
	ProviderVersion    string                    `json:"provider_version"`
	ProfileID          string                    `json:"profile_id"`
	EnvironmentID      string                    `json:"environment_id,omitempty"`
	EnvironmentVersion string                    `json:"environment_version,omitempty"`
	Entrypoint         string                    `json:"entrypoint"`
	Targets            []string                  `json:"targets"`
	PreserveTargets    []string                  `json:"preserve_targets,omitempty"`
	Interfaces         []string                  `json:"interfaces,omitempty"`
	Source             SourceChoice              `json:"source"`
	Fingerprint        string                    `json:"fingerprint"`
}
