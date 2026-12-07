// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package qdex describes the signed QBox archive format shared by the
// installer, catalog and publishers. The application release remains separate.
package qdex

import (
	"fmt"
	"path/filepath"
	"strings"
)

const Version = "1.0"
const Extension = ".qbox"
const LegacyExtension = ".qdex"

// IsPackage accepts legacy archives for installation, history and rollback.
func IsPackage(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case Extension, LegacyExtension:
		return true
	}
	return false
}

func ValidateVersion(version string) error {
	if version != "" && version != Version {
		return fmt.Errorf("unsupported package format %q; supported format is %s", version, Version)
	}
	return nil
}

// ArchiveExtension returns the public filename suffix for new writes and
// exports. Renaming a legacy archive never changes its signed bytes or format.
func ArchiveExtension(_ string) string {
	return Extension
}
