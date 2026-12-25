// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// KeepRuntimeState saves the declared state files of a package whose folder is
// about to be deleted. Afterwards keepDir holds exactly these files, or does
// not exist when there are none.
func KeepRuntimeState(packageDir, alias, keepDir string) error {
	source, err := openExistingRootNoFollow(packageDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the removed package: %w", err)
	}
	defer source.Close()
	raw, err := readVerifiedInstalledFileRoot(source, "manifest.json", MaxManifestBytes, nil)
	if err != nil {
		return fmt.Errorf("verify the removed package: %w", err)
	}
	manifest, err := decodeManifestStrict(raw)
	if err != nil {
		return err
	}
	if manifest.Name != alias {
		return fmt.Errorf("the removed package belongs to %q", manifest.Name)
	}
	base := filepath.Base(keepDir)
	parent, err := openRootNoFollow(filepath.Dir(keepDir), 0700, len(manifest.Runtime.StateFiles) != 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open the folder of kept state: %w", err)
	}
	defer parent.Close()
	fresh := "." + base + ".new"
	if err := parent.RemoveAll(fresh); err != nil {
		return err
	}
	if err := parent.Mkdir(fresh, 0700); err != nil {
		return err
	}
	defer func() { _ = parent.RemoveAll(fresh) }()
	kept, err := keepRuntimeStateFiles(source, parent, fresh, manifest.Runtime.StateFiles)
	if err != nil {
		return err
	}
	if err := parent.RemoveAll(base); err != nil {
		return err
	}
	if kept == 0 {
		return nil
	}
	return parent.Rename(fresh, base)
}

func keepRuntimeStateFiles(source, parent *os.Root, fresh string, names []string) (kept int, err error) {
	target, err := openPinnedChildRoot(parent, fresh)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, target.Close()) }()
	for _, name := range names {
		file, info, err := openRuntimeStateSource(source, name)
		if err != nil {
			return kept, fmt.Errorf("open runtime state %q: %w", name, err)
		}
		if file == nil {
			continue
		}
		path := filepath.FromSlash(name)
		if err = target.MkdirAll(filepath.Dir(path), 0700); err == nil {
			_, err = copyRuntimeStateFile(file, info, target, path)
		}
		if err = errors.Join(err, file.Close()); err != nil {
			return kept, fmt.Errorf("keep runtime state %q: %w", name, err)
		}
		kept++
	}
	return kept, nil
}

// RestoreRuntimeState returns the files KeepRuntimeState saved to the package
// being installed and reports whether it did. It leaves a live app alone, whose
// own files continue.
func (tx *InstallTransaction) RestoreRuntimeState(keepDir string) (bool, error) {
	if tx == nil || tx.Result == nil || tx.stagedRoot == nil || tx.finished || tx.activated {
		return false, errors.New("install transaction is not privately staged")
	}
	if len(tx.Result.Manifest.Runtime.StateFiles) == 0 {
		return false, nil
	}
	if _, err := os.Lstat(tx.installDir); !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	kept, err := openExistingRootNoFollow(keepDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open kept runtime state: %w", err)
	}
	defer kept.Close()
	if err := tx.copyRuntimeStateFromRoot(kept, tx.Result.Manifest.Runtime.StateFiles); err != nil {
		return false, err
	}
	return true, nil
}
