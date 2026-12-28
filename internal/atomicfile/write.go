// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package atomicfile publishes complete files in a single directory operation.
package atomicfile

import (
	"os"
	"path/filepath"
)

// CreatePrivate must never replace an identity already published by another
// process. Link a fully written file instead of exposing an empty destination.
// On filesystems without hard links, fail closed rather than race another key.
func CreatePrivate(path string, data []byte) error {
	return publish(path, data, 0600, os.Link)
}

// Replace publishes a complete replacement; readers never see a partial file.
func Replace(path string, data []byte, mode os.FileMode) error {
	return publish(path, data, mode, os.Rename)
}

func publish(path string, data []byte, mode os.FileMode, commit func(string, string) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".multidex-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return commit(tmp, path)
}
