// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package qdex

import "encoding/json"

// Version remains the legacy writer default. Modern writers opt in explicitly.
const Version2 = "2.0"
const MaxManifestBytes = 1 << 20
const MaxArchiveEntries = 100000

// Compatibility is the same envelope understood by the deployed Store. It is
// not evidence that an artifact has run on one of its declared targets.
type Compatibility struct {
	Targets          []string `json:"targets,omitempty"`
	MinHostVersion   string   `json:"min_host_version,omitempty"`
	RequiredFeatures []string `json:"required_features,omitempty"`
}

// ManifestDocument preserves original bytes for signature verification. Decode
// never rewrites an installed package. Unknown legacy metadata remains in Raw.
type ManifestDocument struct {
	Raw           json.RawMessage   `json:"-"`
	FormatVersion string            `json:"format_version,omitempty"`
	Name          string            `json:"name"`
	Version       string            `json:"version"`
	Index         string            `json:"index,omitempty"`
	Platforms     []string          `json:"platforms,omitempty"`
	Executable    map[string]string `json:"executable,omitempty"`
	Command       string            `json:"command,omitempty"`
	Compatibility *Compatibility    `json:"compatibility,omitempty"`
	Package       *PackageV2        `json:"package,omitempty"`
}

// PackageV2 is deliberately separate from application/API/provider versions.
// Every nested object is closed; optional unknown extensions are namespaced.
type PackageV2 struct {
	Components   []Component                `json:"components"`
	Targets      []Target                   `json:"targets"`
	Artifacts    []Artifact                 `json:"artifacts"`
	Launches     []Launch                   `json:"launches"`
	Requirements Requirements               `json:"requirements"`
	Source       Source                     `json:"source"`
	Build        Build                      `json:"build"`
	Evidence     []Evidence                 `json:"evidence"`
	Extensions   map[string]json.RawMessage `json:"extensions,omitempty"`
}

type ProviderPin struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

type Component struct {
	ID       string      `json:"id"`
	Role     string      `json:"role"` // frontend or backend
	Provider ProviderPin `json:"provider"`
	Profile  string      `json:"profile"`
}

type Target struct {
	ID           string   `json:"id"`
	MinOSVersion string   `json:"min_os_version,omitempty"`
	ABI          string   `json:"abi,omitempty"`
	Features     []string `json:"required_features,omitempty"`
}

type Artifact struct {
	ID        string   `json:"id"`
	Path      string   `json:"path"`
	SHA256    string   `json:"sha256"`
	Size      int64    `json:"size"`
	Role      string   `json:"role"` // executable, script, frontend, source, data, library, lock
	Component string   `json:"component,omitempty"`
	Targets   []string `json:"targets"` // [] means shared; executable/library require exact targets
}

type Launch struct {
	Target      string            `json:"target"`
	Executable  string            `json:"executable,omitempty"`   // artifact ID, never a shell command
	Runtime     string            `json:"runtime,omitempty"`      // requirements.runtime ID
	Entrypoint  string            `json:"entrypoint,omitempty"`   // artifact ID for a managed runtime
	RuntimeArgs []string          `json:"runtime_args,omitempty"` // exact argv before the runtime entrypoint
	Args        []string          `json:"args"`
	CWD         string            `json:"cwd"`
	EnvRefs     map[string]string `json:"env_refs,omitempty"` // host-owned named references, no secret values
	Readiness   Readiness         `json:"readiness"`
	Shutdown    Shutdown          `json:"shutdown"`
	Limits      Limits            `json:"limits,omitempty"`
	Container   *ContainerLaunch  `json:"container,omitempty"`
}

// ContainerLaunch references an offline, immutable docker-save image artifact.
// Host daemon paths/credentials and arbitrary mounts are never package fields.
type ContainerLaunch struct {
	ImageArtifact string `json:"image_artifact"`
	ImageID       string `json:"image_id"`
	Port          int    `json:"port"`
	DataPath      string `json:"data_path,omitempty"`
}

type Readiness struct {
	Kind      string `json:"kind"` // http or process
	Path      string `json:"path,omitempty"`
	TimeoutMS int64  `json:"timeout_ms"`
}

type Shutdown struct {
	GraceMS int64 `json:"grace_ms"`
}

type Limits struct {
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	Processes   int   `json:"processes,omitempty"`
}

type Requirement struct {
	ID              string       `json:"id"`
	Version         string       `json:"version,omitempty"`  // exact provider-resolved version, not a shell expression
	Provider        *ProviderPin `json:"provider,omitempty"` // adapter pin; distinct from the required runtime version
	Required        bool         `json:"required"`
	Targets         []string     `json:"targets"`
	LockArtifact    string       `json:"lock_artifact,omitempty"`
	IntegritySHA256 string       `json:"integrity_sha256,omitempty"`
}

// Installed module dependencies remain the existing top-level dependencies.
type Requirements struct {
	Build    []Requirement `json:"build"`
	Runtime  []Requirement `json:"runtime"`
	Native   []Requirement `json:"native"`
	External []Requirement `json:"external"`
}

type Source struct {
	Policy         string          `json:"policy"` // include (new-build default) or omit
	Artifacts      []string        `json:"artifacts"`
	SnapshotSHA256 string          `json:"snapshot_sha256"`
	Omission       *SourceOmission `json:"omission,omitempty"`
}

// An author-supplied choice_ref is provenance, never host authorization. The
// build planner verifies the actual explicit user choice before omitting files.
type SourceOmission struct {
	Reason    string `json:"reason"`
	ChoiceRef string `json:"choice_ref"`
}

type Build struct {
	RecipeSHA256 string        `json:"recipe_sha256"`
	Providers    []ProviderPin `json:"providers"`
	Toolchains   []ProviderPin `json:"toolchains"`
	Locks        []string      `json:"locks"` // artifact IDs
}

// Evidence is an attributable author claim. Trust in an issuer/receipt is
// evaluated separately by the host; inclusion does not grant trusted status.
type Evidence struct {
	Target         string   `json:"target"`
	Artifact       string   `json:"artifact"`
	ArtifactSHA256 string   `json:"artifact_sha256"`
	SourceSHA256   string   `json:"source_sha256"`
	RecipeSHA256   string   `json:"recipe_sha256"`
	Kind           string   `json:"kind"` // built, runtime, contract, functional
	Issuer         string   `json:"issuer"`
	ReceiptSHA256  string   `json:"receipt_sha256"`
	Tests          []string `json:"tests"`
}

type SourceAvailability struct {
	Policy    string `json:"policy"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

func (d *ManifestDocument) SourceSummary() SourceAvailability {
	if d == nil || d.Package == nil {
		return SourceAvailability{Policy: "legacy", Reason: "source availability is not declared by this package"}
	}
	s := d.Package.Source
	out := SourceAvailability{Policy: s.Policy, Available: s.Policy == "include" && len(s.Artifacts) > 0}
	if s.Omission != nil {
		out.Reason = s.Omission.Reason
	}
	return out
}

type HostCapabilities struct {
	Target          string
	ContainerTarget string // exact verified daemon target, separate from native host OS
	HostVersion     string
	OSVersion       string
	ABI             string
	Features        []string
	// Exact IDs and versions resolved by the host; mere PATH presence is not a proof.
	Requirements map[string]string
}

type TargetSelection struct {
	FormatVersion string
	Target        string
	Artifacts     []Artifact
	Launch        *Launch
	Index         string
	Source        SourceAvailability
	// Legacy paths are not rewritten into a signed v2 manifest.
	LegacyExecutable string
	LegacyCommand    string
}
