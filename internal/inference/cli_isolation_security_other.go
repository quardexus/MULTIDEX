//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import "os"

func protectCLIIsolationPath(path string, directory bool) error {
	mode := os.FileMode(0o600)
	if directory {
		mode = 0o700
	}
	return os.Chmod(path, mode)
}

func cliInputReparsePoint(info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink != 0
}
