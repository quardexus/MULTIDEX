// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"fmt"
	"path"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
)

const managedNodeCommand = "node ./"

// The existing launcher splits Command into argv without a shell. Restrict the
// authored path to a portable single argument; the host supplies node and ./.
func validateNodeEntrypoint(entry string) error {
	if err := validPath(entry); err != nil {
		return fmt.Errorf("invalid Node entrypoint: %w", err)
	}
	for _, part := range strings.Split(entry, "/") {
		for index, c := range part {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || index > 0 && (c == '-' || c == '.') {
				continue
			}
			return fmt.Errorf("Node entrypoint must use ASCII letters, digits, underscores, dots and dashes in package-relative path segments; each segment must start with a letter, digit or underscore")
		}
	}
	switch path.Ext(entry) {
	case ".js", ".cjs", ".mjs":
		return nil
	default:
		return fmt.Errorf("Node entrypoint must be a .js, .cjs or .mjs source file")
	}
}

func withNodeRuntime(manifest installer.Manifest, request RuntimeRequest) (installer.Manifest, error) {
	if len(request.Targets) != 0 {
		return installer.Manifest{}, fmt.Errorf("Node runtime does not accept compilation targets; omit targets")
	}
	if err := validateNodeEntrypoint(request.Entrypoint); err != nil {
		return installer.Manifest{}, err
	}
	// State carry-over is deliberately limited to native executables by the
	// installer. Never silently remove a package's persisted-data contract.
	if len(manifest.Runtime.StateFiles) != 0 {
		return installer.Manifest{}, fmt.Errorf("cannot change to Node while runtime.state_files requires a native executable; the existing state contract must be preserved")
	}
	manifest.Runtime.Mode, manifest.Runtime.GoBuild = "node", nil
	manifest.Command, manifest.Index = managedNodeCommand+request.Entrypoint, ""
	manifest.Executable = nil
	manifest.Platforms = []string{"darwin", "linux", "windows"}
	return manifest, ValidateManifest(manifest)
}

// The launch contract itself is the durable recipe: no additional manifest
// metadata or remembered builder state is needed. Existing noncanonical Node
// commands retain their legacy import/edit behavior.
func managedNodeEntrypoint(manifest installer.Manifest) string {
	if manifest.Runtime.Mode != "node" || manifest.Executable != nil || !strings.HasPrefix(manifest.Command, managedNodeCommand) {
		return ""
	}
	entry := strings.TrimPrefix(manifest.Command, managedNodeCommand)
	if validateNodeEntrypoint(entry) != nil {
		return ""
	}
	return entry
}

func validateManagedNodeCandidate(a Artifact, lookPath func(string) (string, error)) []Diagnostic {
	entry := managedNodeEntrypoint(a.Manifest)
	if entry == "" {
		return nil
	}
	file, exists := fileByPath(a, entry)
	if !exists || !file.Text || file.Bytes == 0 {
		return []Diagnostic{{Code: "missing_build_source", Path: entry, Message: "The managed Node entrypoint must be a nonempty JavaScript source file inside the package."}}
	}
	if _, err := lookPath("node"); err != nil {
		return []Diagnostic{{Code: "toolchain_unavailable", Path: entry, Message: "The managed Node package requires Node.js on the host PATH. No runtime, npm dependencies or package scripts are installed or executed during building."}}
	}
	return nil
}
