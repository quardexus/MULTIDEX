// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build linux || darwin

package selfupdate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Swap keeps target continuously present on POSIX: a durable hard-link (or
// copy fallback) preserves the old inode, then one rename atomically replaces
// target with the verified staged image.
func Swap(staged, target, backup string) error {
	defer func() { _ = RemoveArtifactDirectoryIfEmpty(target) }()
	if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale backup: %w", err)
	}
	if err := os.Link(target, backup); err != nil {
		if copyErr := copyDurableFile(target, backup); copyErr != nil {
			return fmt.Errorf("preserve current executable (link: %v; copy: %w)", err, copyErr)
		}
	}
	if err := syncUpdateDirectories(filepath.Dir(backup)); err != nil {
		_ = os.Remove(backup)
		return fmt.Errorf("sync rollback backup: %w", err)
	}
	if err := os.Rename(staged, target); err != nil {
		return fmt.Errorf("activate staged executable: %w", err)
	}
	if err := syncUpdateDirectories(filepath.Dir(staged), filepath.Dir(target)); err != nil {
		return &CommittedError{Operation: "activate staged executable", Err: err}
	}
	return nil
}

func RollbackFiles(target, backup string) error {
	if err := os.Rename(backup, target); err != nil {
		return fmt.Errorf("atomically restore backup: %w", err)
	}
	if err := syncUpdateDirectories(filepath.Dir(backup), filepath.Dir(target)); err != nil {
		return &CommittedError{Operation: "restore rollback executable", Err: err}
	}
	return nil
}

func copyDurableFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(dst)
		}
	}()
	if _, err = io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

var syncDirectory = syncDirectoryImpl

func syncUpdateDirectories(directories ...string) error {
	seen := make(map[string]struct{}, len(directories))
	for _, directory := range directories {
		directory = filepath.Clean(directory)
		if _, duplicate := seen[directory]; duplicate {
			continue
		}
		seen[directory] = struct{}{}
		if err := syncDirectory(directory); err != nil {
			return err
		}
	}
	return nil
}

func syncDirectoryImpl(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
