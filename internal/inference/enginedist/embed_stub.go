// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !builtinengine

// Package enginedist carries the built-in inference engine dist in release
// builds (-tags builtinengine). This stub keeps plain `go build ./...`
// working without the staged dist payload.
package enginedist

import "io/fs"

// FS reports that no engine is embedded in this build.
func FS() (fs.FS, bool) { return nil, false }
