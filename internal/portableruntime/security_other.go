//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package portableruntime

import (
	"io/fs"
	"os"
	"time"
)

// Unix children retain their purpose-specific modes (including executable
// agent artifacts); the private directory boundary prevents traversal by
// other users.
func hardenSecurityDirectory(root string) error {
	return os.Chmod(root, 0o700)
}

// protectPrivateDirectoryRoot sets the 0700 mode of one root. It never reports
// a write: the mode of the root is the whole boundary, so there is nothing
// below it for a repair walk to check.
func protectPrivateDirectoryRoot(root string) (bool, error) {
	return false, os.Chmod(root, 0o700)
}

// newPrivateEntryRepairer has no per-entry step on Unix: RepairPrivateState
// returns at once and writes no stamp.
func newPrivateEntryRepairer() (string, privateEntryFunc, error) { return "", nil, nil }

func isPortableReparsePoint(fs.FileInfo) bool { return false }

func portableCreationTime(fs.FileInfo) (time.Time, bool) { return time.Time{}, false }
