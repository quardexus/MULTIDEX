//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"errors"
	"fmt"
	"os"
)

func replace(from, to string) error { return os.Rename(from, to) }

// renameIfAbsent moves from to to only when to does not exist; it reports
// os.ErrExist otherwise. A hard link never replaces an existing name; a file
// system without hard links falls back to a checked rename.
func renameIfAbsent(from, to string) error {
	err := os.Link(from, to)
	if err == nil {
		return os.Remove(from)
	}
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s: %w", to, os.ErrExist)
	}
	if _, statErr := os.Lstat(to); statErr == nil {
		return fmt.Errorf("%s: %w", to, os.ErrExist)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return os.Rename(from, to)
}

func pathEqual(a, b string) bool { return a == b }

func syncParentDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
