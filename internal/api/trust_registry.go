// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/securematerial"
)

const maxTrustRegistryBytes int64 = 2 << 20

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
