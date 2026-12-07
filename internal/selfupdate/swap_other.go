// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows && !linux && !darwin

package selfupdate

import (
	"errors"
	"fmt"
	"os"
)

func Swap(staged, target, backup string) error {
	defer func() { _ = RemoveArtifactDirectoryIfEmpty(target) }()
	if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(target, backup); err != nil {
		return err
	}
	if err := os.Rename(staged, target); err != nil {
		_ = os.Rename(backup, target)
		return err
	}
	return nil
}

func RollbackFiles(target, backup string) error {
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(backup, target); err != nil {
		return fmt.Errorf("restore backup: %w", err)
	}
	return nil
}
