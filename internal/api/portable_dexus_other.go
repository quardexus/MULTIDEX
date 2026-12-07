//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import "io/fs"

func isPortableDexusReparsePoint(fs.FileInfo) bool { return false }
