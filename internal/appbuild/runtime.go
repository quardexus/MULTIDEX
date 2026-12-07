// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"fmt"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
)

// RuntimeRequest changes a managed Go or Node recipe. The host chooses output
// paths and writes launch metadata; callers cannot supply arbitrary commands.
type RuntimeRequest struct {
	Kind       string   `json:"kind"`
	Entrypoint string   `json:"entrypoint"`
	Targets    []string `json:"targets"`
}

func WithRuntime(manifest installer.Manifest, request RuntimeRequest) (installer.Manifest, error) {
	if request.Kind == "node" {
		return withNodeRuntime(manifest, request)
	}
	if request.Kind != "go" {
		return installer.Manifest{}, fmt.Errorf("runtime.kind must be go or node; omit runtime to preserve the existing launch recipe")
	}
	recipe := &installer.GoBuildRecipe{Entrypoint: request.Entrypoint, Targets: append([]string(nil), request.Targets...)}
	if err := installer.ValidateGoBuildRecipe(recipe); err != nil {
		return installer.Manifest{}, err
	}
	if recipe.Entrypoint != "." {
		if err := validPath(recipe.Entrypoint); err != nil {
			return installer.Manifest{}, fmt.Errorf("invalid Go entrypoint: %w", err)
		}
	}
	sort.Strings(recipe.Targets)
	manifest.Runtime.Mode, manifest.Runtime.GoBuild = "binary", recipe
	manifest.Command, manifest.Index = "", ""
	manifest.Executable = make(map[string]string, len(recipe.Targets))
	manifest.Platforms = make([]string, 0, len(recipe.Targets))
	for _, target := range recipe.Targets {
		os, _, _ := strings.Cut(target, "-")
		output := "bin/" + manifest.Name + "-" + target
		if os == "windows" {
			output += ".exe"
		}
		manifest.Executable[os] = output
		manifest.Platforms = append(manifest.Platforms, os)
	}
	return manifest, ValidateManifest(manifest)
}
