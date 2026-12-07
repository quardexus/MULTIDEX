// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var sdkVersionPattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+){1,3}$`)
var sdkToolNames = []string{"link", "lib", "rc", "mt"}
var sdkFileNames = []string{"vc_header", "vc_library", "sdk_header", "ucrt_header", "kernel32_library", "ucrt_library"}
var gnuSDKToolNames = []string{"ld", "as"}
var gnuSDKFileNames = []string{"libgcc", "libstdcpp", "libkernel32", "libmingw32", "stdio_header"}

func needsNativeSDK(provider, target string) bool {
	return strings.HasPrefix(target, "windows-") && (provider == "multidex.rust" || provider == "multidex.cpp")
}
func cloneNativeSDK(s *NativeSDK) *NativeSDK {
	if s == nil {
		return nil
	}
	out := *s
	out.Tools = maps.Clone(s.Tools)
	out.Files = maps.Clone(s.Files)
	out.Environment = maps.Clone(s.Environment)
	for k, v := range out.Environment {
		out.Environment[k] = slices.Clone(v)
	}
	return &out
}
func sdkUnavailable(message string) error {
	return &Failure{Code: "incomplete_toolchain", Message: message + " Re-probe or attach the complete native SDK."}
}

// VerifyNativeSDK checks pinned tool/prerequisite bytes and declared directory
// identity. It does not claim every header/library in the OS SDK was hashed.
func VerifyNativeSDK(ctx context.Context, s *NativeSDK, target string) error {
	if s == nil {
		return sdkUnavailable("Windows native builds require verified linker and native SDK prerequisites.")
	}
	if (s.Kind != "windows-msvc" && s.Kind != "windows-gnu") || s.Target != target || !strings.HasPrefix(target, "windows-") || !sdkVersionPattern.MatchString(s.Version) {
		return sdkUnavailable("Native SDK identity differs from the build target.")
	}
	toolNames, fileNames, envNames := sdkToolNames, sdkFileNames, []string{"INCLUDE", "LIB", "LIBPATH"}
	if s.Kind == "windows-gnu" {
		toolNames, fileNames, envNames = gnuSDKToolNames, gnuSDKFileNames, nil
		triple := "x86_64-w64-mingw32"
		if target == "windows-arm64" {
			triple = "aarch64-w64-mingw32"
		}
		if s.OSVersion != triple {
			return sdkUnavailable("The GNU SDK target triple differs from this host.")
		}
	} else if !sdkVersionPattern.MatchString(s.OSVersion) {
		return sdkUnavailable("The Windows SDK version is missing.")
	}
	if len(s.Tools) != len(toolNames) || len(s.Files) != len(fileNames) || len(s.Environment) != len(envNames) {
		return sdkUnavailable("Native SDK evidence is incomplete.")
	}
	for _, group := range []struct {
		names []string
		files map[string]ToolExecutable
	}{{toolNames, s.Tools}, {fileNames, s.Files}} {
		for _, name := range group.names {
			f, ok := group.files[name]
			if !ok || !filepath.IsAbs(f.Path) || !sha256Pattern.MatchString(f.SHA256) {
				return sdkUnavailable("Native SDK prerequisite is missing: " + name)
			}
			real, err := canonicalExistingPath(f.Path)
			if err != nil || filepath.Clean(real) != filepath.Clean(f.Path) {
				return sdkUnavailable("Native SDK prerequisite path changed: " + name)
			}
			digest, err := fileHash(ctx, f.Path)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil || digest != f.SHA256 {
				return sdkUnavailable("Native SDK prerequisite changed: " + name)
			}
		}
	}
	for _, name := range envNames {
		dirs := s.Environment[name]
		if len(dirs) == 0 || len(dirs) > 8 {
			return sdkUnavailable("Native SDK directories are missing: " + name)
		}
		for _, dir := range dirs {
			if !filepath.IsAbs(dir) || strings.ContainsAny(dir, ";\r\n\x00") {
				return sdkUnavailable("Native SDK directory is invalid.")
			}
			real, err := canonicalExistingPath(dir)
			if err != nil || filepath.Clean(real) != filepath.Clean(dir) {
				return sdkUnavailable("Native SDK directory changed.")
			}
			info, err := os.Stat(dir)
			if err != nil || !info.IsDir() {
				return sdkUnavailable("Native SDK directory is unavailable.")
			}
		}
	}
	return ctx.Err()
}

func discoverNativeSDK(ctx context.Context, provider, executable string, host Target) (*NativeSDK, error) {
	if !needsNativeSDK(provider, host.ID()) {
		return nil, nil
	}
	return discoverWindowsNativeSDK(ctx, executable, host)
}

func sdkVersionDirectories(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) > 512 {
		return nil
	}
	var result []string
	for _, entry := range entries {
		if entry.IsDir() && sdkVersionPattern.MatchString(entry.Name()) {
			result = append(result, entry.Name())
		}
	}
	sort.Slice(result, func(i, j int) bool { return newerAcquireVersion(result[i], result[j]) })
	return result
}

func discoverWindowsSDKAt(ctx context.Context, vcRoots, sdkRoots []string, host Target) (*NativeSDK, error) {
	arch := "x64"
	hostDir := "Hostx64"
	if host.Arch == "arm64" {
		arch = "arm64"
		hostDir = "Hostarm64"
	}
	if host.OS != "windows" || !ValidTarget(host.ID()) || len(vcRoots) > 32 || len(sdkRoots) > 32 {
		return nil, sdkUnavailable("Unsupported native SDK discovery target.")
	}
	for _, vcRoot := range vcRoots {
		versions := sdkVersionDirectories(vcRoot)
		if sdkVersionPattern.MatchString(filepath.Base(vcRoot)) {
			versions = []string{filepath.Base(vcRoot)}
			vcRoot = filepath.Dir(vcRoot)
		}
		for _, vcVersion := range versions {
			vc := filepath.Join(vcRoot, vcVersion)
			for _, sdk := range sdkRoots {
				for _, sdkVersion := range sdkVersionDirectories(filepath.Join(sdk, "Lib")) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					include := []string{filepath.Join(vc, "include")}
					for _, part := range []string{"ucrt", "shared", "um", "winrt"} {
						include = append(include, filepath.Join(sdk, "Include", sdkVersion, part))
					}
					libs := []string{filepath.Join(vc, "lib", arch), filepath.Join(sdk, "Lib", sdkVersion, "ucrt", arch), filepath.Join(sdk, "Lib", sdkVersion, "um", arch)}
					s := &NativeSDK{Kind: "windows-msvc", Target: host.ID(), Version: vcVersion, OSVersion: sdkVersion, Tools: map[string]ToolExecutable{}, Files: map[string]ToolExecutable{}, Environment: map[string][]string{"INCLUDE": include, "LIB": libs, "LIBPATH": {libs[0]}}}
					paths := map[string]string{"link": filepath.Join(vc, "bin", hostDir, arch, "link.exe"), "lib": filepath.Join(vc, "bin", hostDir, arch, "lib.exe"), "rc": filepath.Join(sdk, "bin", sdkVersion, arch, "rc.exe"), "mt": filepath.Join(sdk, "bin", sdkVersion, arch, "mt.exe"), "vc_header": filepath.Join(vc, "include", "vcruntime.h"), "vc_library": filepath.Join(vc, "lib", arch, "libcmt.lib"), "sdk_header": filepath.Join(sdk, "Include", sdkVersion, "um", "Windows.h"), "ucrt_header": filepath.Join(sdk, "Include", sdkVersion, "ucrt", "stdio.h"), "kernel32_library": filepath.Join(sdk, "Lib", sdkVersion, "um", arch, "kernel32.lib"), "ucrt_library": filepath.Join(sdk, "Lib", sdkVersion, "ucrt", arch, "ucrt.lib")}
					for name, path := range paths {
						real, err := canonicalExistingPath(path)
						if err != nil {
							continue
						}
						digest, err := fileHash(ctx, real)
						if err != nil {
							continue
						}
						item := ToolExecutable{Path: real, SHA256: digest}
						if name == "link" || name == "lib" || name == "rc" || name == "mt" {
							s.Tools[name] = item
						} else {
							s.Files[name] = item
						}
					}
					for name, dirs := range s.Environment {
						for i, dir := range dirs {
							if real, err := canonicalExistingPath(dir); err == nil {
								s.Environment[name][i] = real
							}
						}
					}
					if err := VerifyNativeSDK(ctx, s, host.ID()); err == nil {
						return s, nil
					}
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, sdkUnavailable("No matching MSVC linker, libraries and Windows SDK were found.")
}
