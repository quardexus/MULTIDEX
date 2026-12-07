// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var dotnetRuntimeVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?$`)

func listedDotnetCoreVersion(output string) string {
	selected := ""
	for _, line := range strings.Split(output, "\n") {
		parts := strings.Fields(line)
		if len(parts) < 3 || parts[0] != "Microsoft.NETCore.App" || !dotnetRuntimeVersion.MatchString(parts[1]) || strings.Contains(parts[1], "-") {
			continue
		}
		if selected == "" || numericDotnetVersionLess(selected, parts[1]) {
			selected = parts[1]
		}
	}
	return selected
}

func numericDotnetVersionLess(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		n, _ := strconv.Atoi(x[i])
		m, _ := strconv.Atoi(y[i])
		if n != m {
			return n < m
		}
	}
	return false
}

func SelectDotnetRuntime(environment Environment, requirement, minimum string) string {
	parts := strings.Split(minimum, ".")
	if len(parts) != 3 {
		return ""
	}
	patch, err := strconv.Atoi(parts[2])
	if err != nil {
		return ""
	}
	selected := ""
	selectedPatch := -1
	prefix := "framework/" + requirement + "/" + parts[0] + "." + parts[1] + "."
	for key, tool := range environment.Tools {
		if !strings.HasPrefix(key, prefix) || !DotnetRuntimeAvailable(environment, requirement, tool.Version) {
			continue
		}
		candidate, err := strconv.Atoi(strings.TrimPrefix(key, prefix))
		if err == nil && candidate >= patch && candidate > selectedPatch {
			selected, selectedPatch = tool.Version, candidate
		}
	}
	return selected
}

func DotnetRuntimeAvailable(environment Environment, requirement, version string) bool {
	tool, ok := environment.Tools["framework/"+requirement+"/"+version]
	return environment.ProviderID == "multidex.dotnet" && dotnetRuntimeVersion.MatchString(version) && ok && tool.Version == version && tool.SHA256 != "" && filepath.IsAbs(tool.Path)
}

// SDK and shared runtime versions are distinct. Record actual framework payload
// evidence rather than relabelling `dotnet --version` as the runtime version.
func discoverDotnetRuntimes(ctx context.Context, executable string) (map[string]ToolExecutable, error) {
	result := map[string]ToolExecutable{}
	for framework, id := range map[string]string{"Microsoft.NETCore.App": "dotnet", "Microsoft.AspNetCore.App": "dotnet-aspnet"} {
		root := filepath.Join(filepath.Dir(executable), "shared", framework)
		entries, err := os.ReadDir(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() || !dotnetRuntimeVersion.MatchString(entry.Name()) {
				continue
			}
			name := "System.Private.CoreLib.dll"
			if id == "dotnet-aspnet" {
				name = "Microsoft.AspNetCore.dll"
			}
			file := filepath.Join(root, entry.Name(), name)
			real, err := canonicalExistingPath(file)
			if err != nil {
				continue
			}
			digest, err := fileHash(ctx, real)
			if err != nil {
				return nil, err
			}
			result["framework/"+id+"/"+entry.Name()] = ToolExecutable{Path: real, SHA256: digest, Version: entry.Name()}
		}
	}
	return result, nil
}
