//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package qboxstore

import "io/fs"

func isArchiveReparsePoint(fs.FileInfo) bool {
	return false
}
