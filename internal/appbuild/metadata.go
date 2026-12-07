// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"fmt"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/modulekind"
)

// WithPackageType changes only the package's catalogue classification. Runtime,
// API declarations (including composed skills), identity and payload are retained.
// Callers omit this operation to preserve an inherited type; an explicit empty
// value is not the legacy manifest default.
func WithPackageType(manifest installer.Manifest, kind string) (installer.Manifest, error) {
	switch kind {
	case modulekind.App, modulekind.Tool, modulekind.Skill:
		manifest.Type = kind
		return manifest, nil
	default:
		return installer.Manifest{}, fmt.Errorf("type must be app, tool or skill; omit it to preserve the existing classification")
	}
}
