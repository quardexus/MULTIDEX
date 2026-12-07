// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
//go:build windows

package stackmanager

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func configureProbeProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

func persistentEnvironmentValues(name string) []string {
	var result []string
	for _, entry := range []struct {
		root registry.Key
		path string
	}{{registry.CURRENT_USER, "Environment"}, {registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`}} {
		key, err := registry.OpenKey(entry.root, entry.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		value, _, err := key.GetStringValue(name)
		key.Close()
		if err != nil {
			continue
		}
		if expanded, err := registry.ExpandString(value); err == nil {
			value = expanded
		}
		if filepath.IsAbs(value) {
			result = append(result, value)
		}
	}
	return result
}

func desktopToolDirectories() []string {
	dirs := commonToolDirectories()
	// Explorer and long-running desktop clients can retain an older PATH even
	// after an SDK installer updates the user's or machine's environment.
	for _, entry := range []struct {
		root registry.Key
		path string
	}{{registry.CURRENT_USER, "Environment"}, {registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`}} {
		key, err := registry.OpenKey(entry.root, entry.path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		value, _, readErr := key.GetStringValue("Path")
		key.Close()
		if readErr != nil {
			continue
		}
		if expanded, err := registry.ExpandString(value); err == nil {
			value = expanded
		}
		dirs = append(dirs, strings.Split(value, ";")...)
	}
	for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs")} {
		if !filepath.IsAbs(root) {
			continue
		}
		for _, rel := range []string{"Go/bin", "nodejs", "dotnet", "PHP", "LLVM/bin"} {
			dirs = append(dirs, filepath.Join(root, filepath.FromSlash(rel)))
		}
		for _, rel := range []string{"Python/Python*", "Java/*/bin", "Eclipse Adoptium/*/bin", "Microsoft/jdk*/bin"} {
			matches, _ := filepath.Glob(filepath.Join(root, filepath.FromSlash(rel)))
			dirs = append(dirs, matches...)
		}
		dirs = append(dirs, visualStudioToolDirectories(root)...)
	}
	return dirs
}

func visualStudioToolDirectories(root string) []string {
	var dirs []string
	for _, rel := range []string{
		"Microsoft Visual Studio/*/*/Common7/IDE/CommonExtensions/Microsoft/CMake/CMake/bin",
		"Microsoft Visual Studio/*/*/Common7/IDE/CommonExtensions/Microsoft/CMake/Ninja",
		"Microsoft Visual Studio/*/*/VC/Tools/MSVC/*/bin/Hostx64/x64",
		"Microsoft Visual Studio/*/*/VC/Tools/MSVC/*/bin/Hostarm64/arm64",
	} {
		matches, _ := filepath.Glob(filepath.Join(root, filepath.FromSlash(rel)))
		if len(matches) <= 64 {
			dirs = append(dirs, matches...)
		}
	}
	return dirs
}
