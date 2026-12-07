//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "io/fs"

func isMemoryReparsePoint(fs.FileInfo) bool { return false }
