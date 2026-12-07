// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package installer

import (
	"fmt"
	"strings"
)

// GoBuildRecipe is data for the host compiler, never a shell command. The
// executable map remains keyed by OS, so a package has one architecture per OS.
type GoBuildRecipe struct {
	Entrypoint string   `json:"entrypoint"`
	Targets    []string `json:"targets"`
}

// ValidateGoBuildRecipe accepts only package-local Go entrypoints and the six
// supported pure-Go targets. It is shared by authoring and signed-package reads.
func ValidateGoBuildRecipe(recipe *GoBuildRecipe) error {
	if recipe == nil {
		return fmt.Errorf("Go build recipe is required")
	}
	if recipe.Entrypoint != "." {
		if err := validateSignedPath(recipe.Entrypoint); err != nil {
			return fmt.Errorf("invalid Go entrypoint: %w", err)
		}
		if strings.HasPrefix(recipe.Entrypoint, "-") || strings.Contains(recipe.Entrypoint, "...") {
			return fmt.Errorf("Go entrypoint must be one package directory, not a flag or package pattern")
		}
	}
	if len(recipe.Targets) < 1 || len(recipe.Targets) > 3 {
		return fmt.Errorf("Go targets must contain one to three OS-architecture pairs")
	}
	seen := map[string]bool{}
	for _, target := range recipe.Targets {
		os, arch, ok := strings.Cut(target, "-")
		if !ok || os != "windows" && os != "linux" && os != "darwin" || arch != "amd64" && arch != "arm64" {
			return fmt.Errorf("unsupported Go target %q; use windows, linux or darwin with amd64 or arm64", target)
		}
		if seen[os] {
			return fmt.Errorf("Go targets must contain only one architecture per OS: %s", os)
		}
		seen[os] = true
	}
	return nil
}

func validateGoBuildManifest(m *Manifest) error {
	if m.Runtime.GoBuild == nil {
		return nil
	}
	if err := ValidateGoBuildRecipe(m.Runtime.GoBuild); err != nil {
		return err
	}
	if m.Runtime.Mode != "binary" || m.Command != "" || len(m.Executable) != len(m.Runtime.GoBuild.Targets) {
		return fmt.Errorf("runtime.go_build requires binary mode and a matching executable map without a command")
	}
	for _, target := range m.Runtime.GoBuild.Targets {
		os, _, _ := strings.Cut(target, "-")
		if m.Executable[os] == "" {
			return fmt.Errorf("runtime.go_build target %s has no declared executable", target)
		}
	}
	return nil
}
