//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/portableruntime"
)

func validateEngineHostPortableProfile(layout portableRuntimeLayout, profile string) error {
	expected := filepath.Join(layout.WebView, "engine")
	if !strings.EqualFold(filepath.Clean(profile), filepath.Clean(expected)) {
		return errors.New("built-in engine WebView2 profile must be the installation's multistor/webview2/engine directory")
	}
	if err := portableruntime.EnsureDirectory(expected, 0o700); err != nil {
		return err
	}
	// WebView2 creates every profile file inside this directory, and it may
	// recreate whole subfolders on its own updates, so the protection it needs
	// is the profile root's ACL with inheritance: each new file and folder
	// inherits the boundary. Only the root is checked here, never the multi-GB
	// model cache below it. A root that had to be rewritten (such as a profile
	// moved in by an older release with its previous ACL) triggers a one-time
	// background verification pass over the profile content.
	return portableruntime.ProtectPrivateSubroot(layout, expected)
}
