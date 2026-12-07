//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"fmt"
	"os"
	"path/filepath"
)

func withIdentityBridge(securityDir string, raw []byte, use func(string) error) error {
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(securityDir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(securityDir, ".qsign-bridge-*.json")
	if err != nil {
		return err
	}
	path := file.Name()
	defer os.Remove(path)
	defer file.Close()
	if err := file.Chmod(0o600); err != nil {
		return err
	}
	if _, err := file.Write(raw); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := use(path); err != nil {
		return err
	}
	return nil
}

func purgeIdentityBridgeFiles(securityDir string) error {
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		return err
	}
	for _, pattern := range []string{".qsign-bridge-*", ".identity-plaintext-*", ".identity-create-*"} {
		matches, err := filepath.Glob(filepath.Join(securityDir, pattern))
		if err != nil {
			return err
		}
		for _, path := range matches {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove stale bridge %s: %w", filepath.Base(path), err)
			}
		}
	}
	return nil
}
