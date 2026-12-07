// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

// Package atomicfs contains filesystem mutations whose completion semantics
// are kept consistent across supported operating systems.
package atomicfs

import (
	"fmt"
	"os"
	"path/filepath"
)

// Rename atomically moves oldPath to newPath on the same filesystem.
func Rename(oldPath, newPath string) error {
	if err := os.Rename(oldPath, newPath); err != nil {
		return err
	}
	newParent := filepath.Dir(newPath)
	if err := syncRenameDirectory(newParent); err != nil {
		return fmt.Errorf("sync renamed payload directory: %w", err)
	}
	oldParent := filepath.Dir(oldPath)
	if oldParent != newParent {
		if err := syncRenameDirectory(oldParent); err != nil {
			return fmt.Errorf("sync old payload directory: %w", err)
		}
	}
	return nil
}

func syncRenameDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
