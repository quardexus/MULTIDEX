// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/quardexus/multidex/internal/installer"
)

// One writable copy per application. Versions live in Git, never in another
// artifact/tree directory. App locks cover checkout, edits, compilation and
// packaging, including callers using a second Workspace or host process.
func (w *Workspace) workingDirectory(app string) (string, error) {
	if !appPattern.MatchString(app) {
		return "", fmt.Errorf("invalid working application")
	}
	if err := realDirectory(w.root); err != nil {
		return "", err
	}
	dir := w.root
	for _, part := range []string{worktreesDirectory, app} {
		dir = filepath.Join(dir, part)
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			if err := w.mkdirAll(dir, 0700); err != nil {
				return "", err
			}
		}
		if err := realDirectory(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// checkoutWorking changes only files whose content/permissions differ. A full
// hash check of existing bytes avoids trusting a stale marker after a crash.
func (w *Workspace) checkoutWorking(ctx context.Context, app string, target *Artifact) (string, error) {
	if target != nil && target.Binding.App != app {
		return "", fmt.Errorf("checkout app binding differs")
	}
	return w.materializeWorking(ctx, app, target)
}

// Used by both editing and explicit forks. Only immutable verified package
// files are materialized; the source app's working tree is never checked out.
func (w *Workspace) materializeWorking(ctx context.Context, app string, target *Artifact) (string, error) {
	dir, err := w.workingDirectory(app)
	if err != nil {
		return "", err
	}
	if target != nil {
		if err := verifySource(ctx, *target); err != nil {
			return "", err
		}
	}
	wantedFiles := map[string]File{}
	wantedDirs := map[string]bool{}
	if target != nil {
		for _, f := range target.Files {
			wantedFiles[f.Path] = f
			for parent := filepath.ToSlash(filepath.Dir(filepath.FromSlash(f.Path))); parent != "."; parent = filepath.ToSlash(filepath.Dir(filepath.FromSlash(parent))) {
				wantedDirs[parent] = true
			}
		}
	}
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := checkContext(ctx); err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || !filepath.IsLocal(rel) {
			return fmt.Errorf("working path escaped application")
		}
		name := filepath.ToSlash(rel)
		_, keepFile := wantedFiles[name]
		keepDir := wantedDirs[name]
		if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() && !keepDir || !entry.IsDir() && !keepFile {
			// WalkDir never follows symlinks. The root and every traversed
			// parent are real directories in our private per-app workspace.
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			if entry.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if target == nil {
		return dir, checkContext(ctx)
	}
	for _, f := range target.Files {
		if err := checkContext(ctx); err != nil {
			return "", err
		}
		path := filepath.Join(dir, filepath.FromSlash(f.Path))
		mode, err := sourceMode(ctx, *target, f.Path)
		if err != nil {
			return "", err
		}
		if f.Role == containerImageRole {
			source, err := containerSourcePath(ctx, *target, f)
			if err != nil {
				return "", err
			}
			if err := verifyContainerPath(ctx, path, f); err != nil {
				if err := checkContext(ctx); err != nil {
					return "", err
				}
				if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
					_ = os.Chmod(path, 0600)
				}
				if err := streamCopyRegular(ctx, source, path, maxContainerImageBytes, &f, false); err != nil {
					return "", err
				}
			}
			if err := os.Chmod(path, mode); err != nil {
				return "", err
			}
			continue
		}
		current, readErr := readRegular(ctx, path, int64(installer.MaxArchiveEntryBytes))
		unchanged := readErr == nil && int64(len(current)) == f.Bytes && digestBytes(current) == f.SHA256
		if !unchanged {
			raw, err := verifiedFile(ctx, *target, f)
			if err != nil {
				return "", err
			}
			// A preceding snapshot may mark a source read-only.
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
				_ = os.Chmod(path, 0600)
			}
			if err := writeFile(ctx, path, raw, false); err != nil {
				return "", err
			}
		}
		if info, err := os.Lstat(path); err != nil {
			return "", err
		} else if info.Mode().Perm() != mode {
			if err := os.Chmod(path, mode); err != nil {
				return "", err
			}
		}
	}
	return dir, checkContext(ctx)
}

func sourceMode(ctx context.Context, a Artifact, name string) (os.FileMode, error) {
	if a.Source != nil {
		entry, ok := a.sourceFiles[name]
		if !ok {
			return 0, fmt.Errorf("source permissions missing: %s", name)
		}
		return entry.mode, nil
	}
	info, err := os.Lstat(filepath.Join(a.TreeDir, filepath.FromSlash(name)))
	if errors.Is(err, os.ErrNotExist) && a.legacyWorkspace != nil {
		fresh, reloadErr := refreshLegacySource(ctx, a)
		if reloadErr != nil {
			return 0, reloadErr
		}
		return sourceMode(ctx, fresh, name)
	}
	if err != nil || !info.Mode().IsRegular() {
		return 0, fmt.Errorf("source permissions unavailable: %s", name)
	}
	return info.Mode().Perm(), nil
}

// WithTree provides the single working copy only for the callback lifetime.
// Callers must not keep TreeDir or call another working-copy method inside fn.
// It is used for packaging, not for normal source reading/history navigation.
func (w *Workspace) WithTree(ctx context.Context, owner, ref string, fn func(Artifact) error) error {
	if fn == nil {
		return fmt.Errorf("working tree callback is required")
	}
	a, err := w.Load(ctx, owner, ref)
	if err != nil {
		return err
	}
	release, err := w.sources.LockNamed(ctx, a.Binding.App)
	if err != nil {
		return err
	}
	defer release()
	a, err = w.Load(ctx, owner, ref)
	if err != nil {
		return err
	}
	a.TreeDir, err = w.checkoutWorking(ctx, a.Binding.App, &a)
	if err != nil {
		return err
	}
	if err := fn(a); err != nil {
		return err
	}
	return checkContext(ctx)
}
