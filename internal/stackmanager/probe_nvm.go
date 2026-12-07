// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

func validateNodeIdentity(raw []byte, version string, host Target) error {
	var identity struct {
		Version  string `json:"version"`
		Platform string `json:"platform"`
		Arch     string `json:"arch"`
	}
	if err := json.Unmarshal(raw, &identity); err != nil {
		return &Failure{Code: "runtime_identity_unknown", Message: "Node returned an invalid runtime identity."}
	}
	platform := identity.Platform
	if platform == "win32" {
		platform = "windows"
	}
	arch := identity.Arch
	if arch == "x64" {
		arch = "amd64"
	}
	if platform != host.OS || arch != host.Arch {
		return &Failure{Code: "runtime_target_mismatch", Message: "Node does not match the selected host operating system and CPU architecture."}
	}
	if strings.TrimPrefix(identity.Version, "v") != version {
		return &Failure{Code: "runtime_version_mismatch", Message: "Node version changed during discovery."}
	}
	return nil
}

var nvmVersionDirectory = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$`)

// GUI discovery reads only directory metadata and declared environment roots;
// it never sources shell profiles, nvm.sh, settings commands or startup scripts.
func nvmToolDirectories() []string {
	home, _ := os.UserHomeDir()
	roots := []string{os.Getenv("NVM_DIR"), filepath.Join(home, ".nvm")}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		roots = append(roots, filepath.Join(xdg, "nvm"))
	}
	var active []string
	if runtime.GOOS == "windows" {
		roots = []string{os.Getenv("NVM_HOME"), filepath.Join(os.Getenv("APPDATA"), "nvm"), filepath.Join(os.Getenv("LOCALAPPDATA"), "nvm")}
		roots = append(roots, persistentEnvironmentValues("NVM_HOME")...)
		active = append([]string{os.Getenv("NVM_SYMLINK")}, persistentEnvironmentValues("NVM_SYMLINK")...)
	}
	return nvmDirectoriesAt(runtime.GOOS, roots, active)
}

func nvmDirectoriesAt(goos string, roots, active []string) []string {
	seen := map[string]bool{}
	var result []string
	add := func(path string) {
		if !filepath.IsAbs(path) {
			return
		}
		path = filepath.Clean(path)
		key := path
		if goos == "windows" {
			key = strings.ToLower(key)
		}
		if !seen[key] {
			seen[key] = true
			result = append(result, path)
		}
	}
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			continue
		}
		versions := root
		if goos != "windows" {
			versions = filepath.Join(root, "versions", "node")
		}
		entries, err := os.ReadDir(versions)
		if err != nil || len(entries) > 512 {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || !nvmVersionDirectory.MatchString(entry.Name()) {
				continue
			}
			path := filepath.Join(versions, entry.Name())
			if goos != "windows" {
				path = filepath.Join(path, "bin")
			}
			add(path)
		}
	}
	for _, path := range active {
		add(path)
	}
	sort.Strings(result)
	return result
}
