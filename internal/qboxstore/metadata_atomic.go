// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package qboxstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var replaceMetadataFile = replaceMetadataFileDurable

// writeMetadataAtomic keeps metadata.json either entirely old or entirely new.
// The temporary file lives beside the target so the final durable replacement
// is atomic on local volumes and SMB shares alike.
func writeMetadataAtomic(path string, data []byte, mode os.FileMode) (resultErr error) {
	dir := filepath.Dir(path)
	parent, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !parent.IsDir() || parent.Mode()&os.ModeSymlink != 0 {
		return errors.New("metadata parent is not a real directory")
	}
	if target, statErr := os.Lstat(path); statErr == nil {
		if !target.Mode().IsRegular() || target.Mode()&os.ModeSymlink != 0 {
			return errors.New("metadata target is not a real regular file")
		}
		mode = target.Mode().Perm()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}

	temporary, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	replaced := false
	defer func() {
		if replaced {
			return
		}
		if removeErr := os.Remove(temporaryPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, fmt.Errorf("remove metadata temporary file: %w", removeErr))
		}
	}()
	if err := temporary.Chmod(mode); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := replaceMetadataFile(temporaryPath, path); err != nil {
		return err
	}
	replaced = true
	return nil
}
