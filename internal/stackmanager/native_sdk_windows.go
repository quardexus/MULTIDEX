// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
//go:build windows

package stackmanager

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/processguard"
	"golang.org/x/sys/windows/registry"
)

func discoverWindowsNativeSDK(ctx context.Context, executable string, host Target) (*NativeSDK, error) {
	if strings.EqualFold(filepath.Base(executable), "g++.exe") {
		return discoverGNUWindowsSDK(ctx, executable, host)
	}
	vcRoots := []string{}
	// A directly selected MSVC compiler pins its own toolset, before generic
	// discovery. No command script or inherited developer-prompt env is evaluated.
	dir := filepath.Dir(executable)
	for i := 0; i < 6; i++ {
		if filepath.Base(filepath.Dir(dir)) == "MSVC" {
			vcRoots = append(vcRoots, dir)
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	programFiles := os.Getenv("ProgramFiles(x86)")
	if filepath.IsAbs(programFiles) {
		vswhere := filepath.Join(programFiles, "Microsoft Visual Studio", "Installer", "vswhere.exe")
		if info, err := os.Stat(vswhere); err == nil && info.Mode().IsRegular() {
			queryCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			cmd := exec.Command(vswhere, "-products", "*", "-requires", "Microsoft.VisualStudio.Component.VC.Tools.x86.x64", "-format", "json")
			output := &boundedOutput{limit: probeOutputLimit}
			cmd.Stdout = output
			cmd.Stderr = &boundedOutput{limit: 4096}
			err := processguard.Run(queryCtx, cmd)
			cancel()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var installations []struct {
				Path       string `json:"installationPath"`
				Complete   bool   `json:"isComplete"`
				Launchable bool   `json:"isLaunchable"`
			}
			if err == nil && json.Unmarshal(output.Bytes(), &installations) == nil && len(installations) <= 32 {
				for _, installation := range installations {
					if installation.Complete && installation.Launchable && filepath.IsAbs(installation.Path) {
						vcRoots = append(vcRoots, filepath.Join(installation.Path, "VC", "Tools", "MSVC"))
					}
				}
			}
		}
	}
	sdkRoots := []string{}
	for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
		key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows Kits\Installed Roots`, registry.QUERY_VALUE|view)
		if err != nil {
			continue
		}
		root, _, err := key.GetStringValue("KitsRoot10")
		key.Close()
		if err == nil && filepath.IsAbs(root) {
			sdkRoots = append(sdkRoots, root)
		}
	}
	if len(sdkRoots) == 0 && filepath.IsAbs(programFiles) {
		sdkRoots = append(sdkRoots, filepath.Join(programFiles, "Windows Kits", "10"))
	}
	return discoverWindowsSDKAt(ctx, vcRoots, sdkRoots, host)
}

func querySDKExecutable(ctx context.Context, executable string, args ...string) (string, error) {
	queryCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.Command(executable, args...)
	output := &boundedOutput{limit: probeOutputLimit}
	cmd.Stdout = output
	cmd.Stderr = &boundedOutput{limit: 4096}
	if err := processguard.Run(queryCtx, cmd); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", sdkUnavailable("The selected compiler could not identify its native SDK.")
	}
	text := strings.TrimSpace(output.String())
	if text == "" || strings.ContainsAny(text, "\r\n\x00") {
		return "", sdkUnavailable("The compiler returned an ambiguous SDK path.")
	}
	return text, nil
}

func discoverGNUWindowsSDK(ctx context.Context, executable string, host Target) (*NativeSDK, error) {
	triple, err := querySDKExecutable(ctx, executable, "-dumpmachine")
	if err != nil {
		return nil, err
	}
	want := "x86_64-w64-mingw32"
	if host.Arch == "arm64" {
		want = "aarch64-w64-mingw32"
	}
	if triple != want {
		return nil, sdkUnavailable("The selected GNU compiler does not target " + host.ID() + ".")
	}
	version, err := querySDKExecutable(ctx, executable, "-dumpfullversion")
	if err != nil {
		return nil, err
	}
	s := &NativeSDK{Kind: "windows-gnu", Target: host.ID(), Version: version, OSVersion: triple, Tools: map[string]ToolExecutable{}, Files: map[string]ToolExecutable{}, Environment: map[string][]string{}}
	paths := map[string]string{"ld": filepath.Join(filepath.Dir(executable), "ld.exe"), "as": filepath.Join(filepath.Dir(executable), "as.exe"), "stdio_header": filepath.Join(filepath.Dir(filepath.Dir(executable)), triple, "include", "stdio.h")}
	for name, library := range map[string]string{"libgcc": "libgcc.a", "libstdcpp": "libstdc++.a", "libkernel32": "libkernel32.a", "libmingw32": "libmingw32.a"} {
		path, err := querySDKExecutable(ctx, executable, "-print-file-name="+library)
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(path) {
			return nil, sdkUnavailable("GNU SDK library was not found: " + library)
		}
		paths[name] = filepath.Clean(path)
	}
	for name, path := range paths {
		real, err := canonicalExistingPath(path)
		if err != nil {
			return nil, sdkUnavailable("GNU SDK prerequisite is missing: " + name)
		}
		digest, err := fileHash(ctx, real)
		if err != nil {
			return nil, err
		}
		tool := ToolExecutable{Path: real, SHA256: digest}
		if name == "ld" || name == "as" {
			s.Tools[name] = tool
		} else {
			s.Files[name] = tool
		}
	}
	if err := VerifyNativeSDK(ctx, s, host.ID()); err != nil {
		return nil, err
	}
	return s, nil
}
