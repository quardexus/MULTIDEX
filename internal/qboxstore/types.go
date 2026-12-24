// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// DTO/model types for the qboxstore catalog (manifest, product, release,
// update info, and on-disk metadata structures).
package qboxstore

import (
	"time"

	"github.com/quardexus/multidex/internal/qdex"
)

// Manifest is the public subset of manifest.json used by store catalogs.
type Manifest struct {
	Admission     *AdmissionConstraints `json:"admission,omitempty"`
	FormatVersion string                `json:"format_version,omitempty"`
	Name          string                `json:"name"`
	DisplayName   string                `json:"display_name,omitempty"`
	Version       string                `json:"version"`
	BasedOn       string                `json:"based_on,omitempty"`
	Description   string                `json:"description,omitempty"`
	Category      string                `json:"category,omitempty"`
	// Type is the module kind: "app", "tool" or "skill". Empty means "app" —
	// packages built before the kind existed stay valid. It is presentation
	// metadata for catalogs, never an API permission boundary.
	Type          string                   `json:"type,omitempty"`
	Frontend      bool                     `json:"frontend,omitempty"`
	Icon          string                   `json:"icon,omitempty"`
	Platforms     []string                 `json:"platforms,omitempty"`
	Runtime       RuntimeInfo              `json:"runtime,omitempty"`
	Dependencies  qdex.Dependencies        `json:"dependencies,omitempty"`
	Executable    map[string]string        `json:"executable,omitempty"`
	Command       string                   `json:"command,omitempty"`
	Index         string                   `json:"index,omitempty"`
	Compatibility *Compatibility           `json:"compatibility,omitempty"`
	Source        *qdex.SourceAvailability `json:"source,omitempty"`
	Requirements  *qdex.Requirements       `json:"requirements,omitempty"`

	builtAt string // from signature.json
}

// RuntimeInfo describes external runtime requirements for a .qbox package.
type RuntimeInfo struct {
	Mode         string              `json:"mode,omitempty"`
	Dependencies []RuntimeDependency `json:"dependencies,omitempty"`
}

// RuntimeDependency describes a tool/runtime expected on the target machine.
type RuntimeDependency struct {
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Version  string `json:"version,omitempty"`
	Required bool   `json:"required,omitempty"`
}

// Product describes an app available in the catalog.
type Product struct {
	Admission     *AdmissionConstraints    `json:"admission,omitempty"`
	Requirements  *qdex.Requirements       `json:"requirements,omitempty"`
	Source        *qdex.SourceAvailability `json:"source,omitempty"`
	Icon          string                   `json:"icon,omitempty"`
	FormatVersion string                   `json:"format_version,omitempty"`
	Compatibility *Compatibility           `json:"compatibility,omitempty"`
	Name          string                   `json:"name"`
	DisplayName   string                   `json:"display_name,omitempty"`
	Version       string                   `json:"version,omitempty"`
	Description   string                   `json:"description,omitempty"`
	Category      string                   `json:"category,omitempty"`
	Type          string                   `json:"type,omitempty"`
	Frontend      bool                     `json:"frontend,omitempty"`
	Platforms     []string                 `json:"platforms,omitempty"`
	Runtime       RuntimeInfo              `json:"runtime,omitempty"`
	Dependencies  qdex.Dependencies        `json:"dependencies,omitempty"`
	Shared        bool                     `json:"shared"`
	Archived      bool                     `json:"archived"`
	Channels      []string                 `json:"channels,omitempty"`
	UpdatedAt     time.Time                `json:"updated_at,omitempty"`
}

// Release describes one archived .qbox version.
type Release struct {
	Admission     *AdmissionConstraints    `json:"admission,omitempty"`
	Requirements  *qdex.Requirements       `json:"requirements,omitempty"`
	Source        *qdex.SourceAvailability `json:"source,omitempty"`
	DisplayName   string                   `json:"display_name,omitempty"`
	Description   string                   `json:"description,omitempty"`
	Category      string                   `json:"category,omitempty"`
	Type          string                   `json:"type,omitempty"`
	Frontend      bool                     `json:"frontend,omitempty"`
	Icon          string                   `json:"icon,omitempty"`
	FormatVersion string                   `json:"format_version,omitempty"`
	Compatibility *Compatibility           `json:"compatibility,omitempty"`
	Version       string                   `json:"version"`
	BasedOn       string                   `json:"based_on,omitempty"`
	Channel       string                   `json:"channel,omitempty"`
	Filename      string                   `json:"filename"`
	Size          int64                    `json:"size"`
	Sha256        string                   `json:"sha256,omitempty"`
	Notes         string                   `json:"notes,omitempty"`
	PublishedAt   time.Time                `json:"published_at"` // date of the archive file
	BuiltAt       string                   `json:"-"`            // from the signature; empty when it has none
	DownloadURL   string                   `json:"download_url,omitempty"`
	Platforms     []string                 `json:"platforms,omitempty"`
	Runtime       RuntimeInfo              `json:"runtime,omitempty"`
	Dependencies  qdex.Dependencies        `json:"dependencies,omitempty"`

	// Reuse the manifest already read by the release scan for catalog summaries.
	// It belongs to this exact archive/channel and is not part of the public DTO.
	manifest *Manifest
}

// UpdateInfo is returned by CheckCompatibleUpdate when a newer version is available.
type UpdateInfo struct {
	Admission     *AdmissionConstraints    `json:"admission,omitempty"`
	Requirements  *qdex.Requirements       `json:"requirements,omitempty"`
	Source        *qdex.SourceAvailability `json:"source,omitempty"`
	Platforms     []string                 `json:"platforms,omitempty"`
	Runtime       RuntimeInfo              `json:"runtime,omitempty"`
	Dependencies  qdex.Dependencies        `json:"dependencies,omitempty"`
	BasedOn       string                   `json:"based_on,omitempty"`
	FormatVersion string                   `json:"format_version,omitempty"`
	Compatibility *Compatibility           `json:"compatibility,omitempty"`
	Product       string                   `json:"product"`
	Version       string                   `json:"version"`
	Channel       string                   `json:"channel"`
	Filename      string                   `json:"filename"`
	DownloadURL   string                   `json:"url"`
	Size          int64                    `json:"size"`
	Sha256        string                   `json:"sha256,omitempty"`
	Notes         string                   `json:"notes,omitempty"`
}

type metadata struct {
	Apps map[string]appMetadata `json:"apps"`
}

// AdmissionConstraints is a bounded projection of a fully verified package.
// It describes requirements, never claims that a particular host meets them.
type AdmissionConstraints struct {
	Targets  []qdex.Target       `json:"targets"`
	Launches []LaunchConstraints `json:"launches"`
}
type LaunchConstraints struct {
	Target    string                `json:"target"`
	Readiness qdex.Readiness        `json:"readiness"`
	Shutdown  qdex.Shutdown         `json:"shutdown"`
	Limits    qdex.Limits           `json:"limits"`
	EnvRefs   map[string]string     `json:"env_refs,omitempty"`
	Container *qdex.ContainerLaunch `json:"container,omitempty"`
}

type appMetadata struct {
	Shared       bool              `json:"shared"`
	DisplayName  string            `json:"display_name,omitempty"`
	Description  string            `json:"description,omitempty"`
	Category     string            `json:"category,omitempty"`
	Type         string            `json:"type,omitempty"`
	Frontend     bool              `json:"frontend,omitempty"`
	Icon         string            `json:"icon,omitempty"`
	Platforms    []string          `json:"platforms,omitempty"`
	Runtime      RuntimeInfo       `json:"runtime,omitempty"`
	Dependencies qdex.Dependencies `json:"dependencies,omitempty"`
	UpdatedAt    time.Time         `json:"updated_at,omitempty"`
}
