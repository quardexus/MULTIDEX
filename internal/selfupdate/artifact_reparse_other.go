//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package selfupdate

import "io/fs"

func isArtifactReparsePoint(fs.FileInfo) bool { return false }
