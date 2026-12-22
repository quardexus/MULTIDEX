//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"unicode/utf16"

	"github.com/quardexus/multidex/internal/installer"
	"golang.org/x/sys/windows"
)

// CreateProcess rejects a long current directory even with a \\?\ prefix.
// cmd/go also sets that directory when spawning compile/link, so -C alone
// cannot fix it. Build a verified, disposable copy without changing process
// cwd, drive mappings or adding junctions to the persistent artifact store.
func prepareGoBuildDirectory(ctx context.Context, a Artifact) (string, func() error, error) {
	// Windows process creation can itself stall before returning a process
	// handle when the parent's TMP/TEMP exceeds MAX_PATH. A child-specific
	// environment cannot repair that host condition; return before starting.
	if len(utf16.Encode([]rune(os.Getenv("TMP")))) >= windows.MAX_PATH || len(utf16.Encode([]rune(os.Getenv("TEMP")))) >= windows.MAX_PATH {
		return "", nil, errors.New("Windows cannot start the Go toolchain while the host TMP or TEMP exceeds 259 characters; use a shorter host temporary directory")
	}
	if len(utf16.Encode([]rune(a.TreeDir))) < 248 {
		return a.TreeDir, func() error { return nil }, nil
	}
	tempRoot, err := managedGoTempRoot()
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(tempRoot, "mdx-go-")
	if err != nil {
		return "", nil, err
	}
	if len(utf16.Encode([]rune(dir))) >= 248 {
		return "", nil, errors.Join(errors.New("temporary Go directory exceeds the Windows working-directory limit"), os.Remove(dir))
	}
	if err := copyIndexedTree(ctx, a.TreeDir, dir, a.Files); err != nil {
		return "", nil, errors.Join(err, os.RemoveAll(dir))
	}
	finish := func() (resultErr error) {
		defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(dir)) }()
		if err := checkContext(ctx); err != nil {
			return err
		}
		// Only the managed compiler's known outputs return to the candidate.
		// Missing outputs also propagate after a failed compilation, so an old
		// EXE cannot survive as if it belonged to the edited source.
		names := []string{"go.mod", "go.sum"}
		for _, output := range a.Manifest.Executable {
			names = append(names, output)
		}
		for _, name := range names {
			source := filepath.Join(dir, filepath.FromSlash(name))
			target := filepath.Join(a.TreeDir, filepath.FromSlash(name))
			raw, err := readRegular(ctx, source, int64(installer.MaxArchiveEntryBytes))
			if errors.Is(err, os.ErrNotExist) {
				if err = os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if err = writeFile(ctx, target, raw, false); err != nil {
				return err
			}
		}
		return nil
	}
	return dir, finish, nil
}

func managedGoTempRoot() (string, error) {
	// Portable installations can place TEMP inside their own long path.
	// The user's local cache provides a short parent for compiler scratch and
	// cache data while leaving the persistent app/artifact storage in place.
	// Inspect the environment before GetTempPath2, which can itself stall on
	// a path exceeding MAX_PATH on supported Windows versions.
	if len(utf16.Encode([]rune(os.Getenv("TMP")))) > 200 || len(utf16.Encode([]rune(os.Getenv("TEMP")))) > 200 {
		return os.UserCacheDir()
	}
	return os.TempDir(), nil
}
