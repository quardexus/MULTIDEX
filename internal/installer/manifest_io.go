// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/qdex"
)

func decodeManifestStrict(raw []byte) (*Manifest, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("manifest must contain exactly one JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if _, present := fields["format_version"]; present && manifest.FormatVersion == "" {
		return nil, fmt.Errorf("format_version must be a non-empty version string")
	}
	if manifest.FormatVersion == qdex.Version2 {
		document, err := qdex.DecodePackageManifest(raw)
		if err != nil {
			return nil, err
		}
		manifest.packageDocument = document
	}
	normalizeManifest(&manifest)
	if err := validateManifest(&manifest); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// ReadInstalledManifest reads an installed descriptor through an os.Root and
// a hard schema-size limit. Startup scans and routine UI calls must not perform
// an unbounded read from a mutable/shared install tree before integrity checks.
func ReadInstalledManifest(installDir string) (*Manifest, error) {
	rootInfo, err := os.Lstat(installDir)
	if err != nil {
		return nil, err
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("installed package root is not a real directory")
	}
	root, err := os.OpenRoot(installDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	raw, err := readRootRegularFileBounded(root, "manifest.json", MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	manifest, err := decodeManifestStrict(raw)
	if err != nil {
		return nil, err
	}
	if manifest.Name != filepath.Base(filepath.Clean(installDir)) {
		return nil, fmt.Errorf("installed manifest alias does not match its directory")
	}
	return manifest, nil
}
