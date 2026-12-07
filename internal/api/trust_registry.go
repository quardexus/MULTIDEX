// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/securematerial"
)

const maxTrustRegistryBytes int64 = 2 << 20

type trustRegistryReplaceFunc func(staged, target string) error
type trustRegistrySyncDirFunc func(path string) error

// writeTrustRegistryAtomically protects device-local trust decisions from a
// partial write during a crash or power loss. The staged file lives beside the
// target so the final replacement stays on one filesystem.
func writeTrustRegistryAtomically(path string, data []byte) error {
	return securematerial.AtomicWrite(path, data, maxTrustRegistryBytes)
}

// trustRegistryUnreadable is the refusal to change a registry that cannot
// be read.
func trustRegistryUnreadable(path string, err error) error {
	return fmt.Errorf("the trust registry %s cannot be read and is left unchanged: %w", filepath.Base(path), err)
}

func readTrustRegistry(path string, target interface{}) error {
	raw, err := securematerial.ReadBounded(path, maxTrustRegistryBytes)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("decode trust registry: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("trust registry must contain exactly one JSON object")
	}
	return nil
}

func writeTrustRegistryAtomicallyWith(
	path string,
	data []byte,
	replace trustRegistryReplaceFunc,
	syncDir trustRegistrySyncDirFunc,
) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replace(tmpPath, path); err != nil {
		return err
	}
	committed = true
	return syncDir(dir)
}
