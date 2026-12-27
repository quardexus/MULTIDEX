// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/processguard"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const plannedCommandTimeout = 30 * time.Minute

// runPlannedCommand only starts a pinned SDK executable or pinned companion.
// A shell or a program looked up from the project's directory is never used.
// This is process ownership and environment isolation, not a code sandbox.
// It returns what the program answered on stdout, or the end of all its output
// when it failed.
func runPlannedCommand(ctx context.Context, a Artifact, execution PlanExecution, program string, args ...string) (string, error) {
	if err := checkContext(ctx); err != nil {
		return "", err
	}
	if !filepath.IsAbs(program) || !filepath.IsAbs(a.TreeDir) || !filepath.IsAbs(a.DexPath) {
		return "", fmt.Errorf("planned build requires absolute host-owned paths")
	}
	expected := ""
	if program == execution.Environment.Executable {
		expected = execution.Environment.SHA256
	}
	for _, tool := range execution.Environment.Tools {
		if program == tool.Path {
			expected = tool.SHA256
		}
	}
	if sdk := execution.Environment.NativeSDK; sdk != nil {
		if err := stackmanager.VerifyNativeSDK(ctx, sdk, execution.Environment.Target); err != nil {
			return "", err
		}
		for _, tool := range sdk.Tools {
			if program == tool.Path {
				expected = tool.SHA256
			}
		}
	}
	if expected == "" {
		return "", fmt.Errorf("build command is not part of the pinned development environment")
	}
	digest, _, err := digestRegular(ctx, program, 512<<20)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil || digest != expected {
		return "", fmt.Errorf("pinned build executable changed before execution")
	}
	cacheRoot := plannedCacheRoot(a, execution)
	for _, relative := range []string{"", "home", "temp", "npm", "pip", "cargo", "nuget", "go-build", "go-mod", "gopath"} {
		if err = os.MkdirAll(filepath.Join(cacheRoot, relative), 0700); err != nil {
			return "", err
		}
	}
	env, err := plannedBuildEnvironment(execution, cacheRoot)
	if err != nil {
		return "", err
	}
	if enabled, _ := ctx.Value(dependencyResolutionNetworkKey{}).(bool); enabled {
		for i, value := range env {
			if strings.HasPrefix(value, "COMPOSER_DISABLE_NETWORK=") {
				env[i] = "COMPOSER_DISABLE_NETWORK=0"
			}
		}
	}
	env = append(env, rustFlags(a, execution, cacheRoot)...)
	commandCtx, cancel := context.WithTimeout(ctx, plannedCommandTimeout)
	defer cancel()
	cmd := exec.Command(program, args...)
	cmd.Dir = a.TreeDir
	cmd.Env = env
	answer := &compilerOutput{limit: 16 << 20}
	stdoutTail := &compilerOutput{limit: 64 << 10, tail: true}
	stderrTail := &compilerOutput{limit: 64 << 10, tail: true}
	cmd.Stdout, cmd.Stderr = io.MultiWriter(answer, stdoutTail), stderrTail
	if err = processguard.Run(commandCtx, cmd); err != nil {
		// Append stderr after stdout so concurrent pipe reads never bury errors.
		var parts []string
		if len(stdoutTail.data) > 0 {
			parts = append(parts, string(stdoutTail.data))
		}
		if len(stderrTail.data) > 0 {
			parts = append(parts, string(stderrTail.data))
		}
		text := strings.ToValidUTF8(strings.Join(parts, ""), "")
		if stdoutTail.truncated || stderrTail.truncated {
			text = "[the beginning of the output is left out]\n" + text
		}
		return text, stoppedByLimit(ctx, err, plannedCommandTimeout)
	}
	text := string(answer.data)
	if answer.truncated {
		return text, fmt.Errorf("%s answered more than 16 MiB", filepath.Base(program))
	}
	after, _, err := digestRegular(ctx, program, 512<<20)
	if err != nil || after != expected {
		return text, fmt.Errorf("pinned build executable changed while the build ran")
	}
	if sdk := execution.Environment.NativeSDK; sdk != nil {
		if err := stackmanager.VerifyNativeSDK(ctx, sdk, execution.Environment.Target); err != nil {
			return text, err
		}
	}
	return text, nil
}

func plannedBuildEnvironment(execution PlanExecution, root string) ([]string, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("build cache root must be absolute")
	}
	values := map[string]string{}
	// Host compiler/OS variables are explicit; provider credentials, user npm
	// configuration, ambient Python paths and inherited Go workspace overrides
	// cannot leak into an unrelated application's dependency resolution.
	for _, key := range []string{"SystemRoot", "WINDIR", "COMSPEC", "SystemDrive", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "ProgramData", "ALLUSERSPROFILE", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy", "INCLUDE", "LIB", "LIBPATH", "SDKROOT", "MACOSX_DEPLOYMENT_TARGET", "OS", "PROCESSOR_ARCHITECTURE", "PROCESSOR_ARCHITEW6432", "NUMBER_OF_PROCESSORS"} {
		if value := os.Getenv(key); value != "" {
			values[key] = value
		}
	}
	pathDirs := []string{filepath.Dir(execution.Environment.Executable)}
	toolNames := []string{}
	for name := range execution.Environment.Tools {
		toolNames = append(toolNames, name)
	}
	sort.Strings(toolNames)
	for _, name := range toolNames {
		tool := execution.Environment.Tools[name]
		if filepath.IsAbs(tool.Path) {
			pathDirs = append(pathDirs, filepath.Dir(tool.Path))
		}
	}
	if sdk := execution.Environment.NativeSDK; sdk != nil {
		names := make([]string, 0, len(sdk.Tools))
		for name := range sdk.Tools {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			tool := sdk.Tools[name]
			if filepath.IsAbs(tool.Path) {
				pathDirs = append(pathDirs, filepath.Dir(tool.Path))
			}
		}
		for _, name := range []string{"INCLUDE", "LIB", "LIBPATH"} {
			values[name] = strings.Join(sdk.Environment[name], string(os.PathListSeparator))
		}
		if execution.Spec.ProviderID == "multidex.rust" && sdk.Kind == "windows-msvc" {
			arch := "X86_64"
			if execution.Environment.Target == "windows-arm64" {
				arch = "AARCH64"
			}
			values["CARGO_TARGET_"+arch+"_PC_WINDOWS_MSVC_LINKER"] = sdk.Tools["link"].Path
		}
	}
	if runtime.GOOS == "windows" {
		if system := os.Getenv("SystemRoot"); filepath.IsAbs(system) {
			pathDirs = append(pathDirs, filepath.Join(system, "System32"), system)
		}
	} else {
		pathDirs = append(pathDirs, "/usr/bin", "/bin")
	}
	seen := map[string]bool{}
	unique := []string{}
	for _, directory := range pathDirs {
		key := directory
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if !seen[key] && filepath.IsAbs(directory) {
			seen[key] = true
			unique = append(unique, directory)
		}
	}
	values["PATH"] = strings.Join(unique, string(os.PathListSeparator))
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "DOTNET_CLI_HOME"} {
		values[key] = filepath.Join(root, "home")
	}
	for _, key := range []string{"TEMP", "TMP", "TMPDIR"} {
		values[key] = filepath.Join(root, "temp")
	}
	values["NPM_CONFIG_CACHE"] = filepath.Join(root, "npm")
	values["NPM_CONFIG_USERCONFIG"] = os.DevNull
	values["PIP_CACHE_DIR"] = filepath.Join(root, "pip")
	values["PIP_CONFIG_FILE"] = os.DevNull
	values["PIP_DISABLE_PIP_VERSION_CHECK"] = "1"
	values["COMPOSER_HOME"] = filepath.Join(root, "composer")
	values["COMPOSER_CACHE_DIR"] = filepath.Join(root, "composer-cache")
	values["COMPOSER_DISABLE_NETWORK"] = "1"
	values["COMPOSER_ALLOW_SUPERUSER"] = "1"
	values["PYTHONNOUSERSITE"] = "1"
	values["PYTHONPYCACHEPREFIX"] = filepath.Join(root, "pycache")
	values["CARGO_HOME"] = filepath.Join(root, "cargo")
	values["CARGO_BUILD_JOBS"] = "2"
	values["NUGET_PACKAGES"] = filepath.Join(root, "nuget")
	values["DOTNET_CLI_TELEMETRY_OPTOUT"] = "1"
	values["DOTNET_SKIP_FIRST_TIME_EXPERIENCE"] = "1"
	values["DOTNET_GENERATE_ASPNET_CERTIFICATE"] = "false"
	values["DOTNET_NOLOGO"] = "1"
	// Otherwise the SDK writes this temporary home into the user's PATH in the registry.
	values["DOTNET_ADD_GLOBAL_TOOLS_TO_PATH"] = "0"
	values["GOCACHE"] = filepath.Join(root, "go-build")
	values["GOMODCACHE"] = filepath.Join(root, "go-mod")
	values["GOPATH"] = filepath.Join(root, "gopath")
	values["GOWORK"] = "off"
	values["GOENV"] = "off"
	values["GOTOOLCHAIN"] = "local"
	values["CMAKE_BUILD_PARALLEL_LEVEL"] = "2"
	switch execution.Spec.ProviderID {
	case "multidex.jvm":
		values["JAVA_HOME"] = filepath.Dir(filepath.Dir(execution.Environment.Executable))
	case "multidex.dotnet":
		values["DOTNET_ROOT"] = filepath.Dir(execution.Environment.Executable)
	case "multidex.rust":
		values["RUSTC"] = execution.Environment.Executable
	}
	keys := []string{}
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result, nil
}

// rustFlags keep the folders of this computer out of the program and link the C
// runtime of Windows into it. A project with its own Cargo configuration decides
// for itself: Cargo would drop its flags.
func rustFlags(a Artifact, execution PlanExecution, cacheRoot string) []string {
	if execution.Spec.ProviderID != "multidex.rust" {
		return nil
	}
	for _, name := range []string{".cargo/config.toml", ".cargo/config"} {
		if _, ok := fileByPath(a, name); ok {
			return nil
		}
	}
	flags := []string{"--remap-path-prefix=" + a.TreeDir + "=/app", "--remap-path-prefix=" + filepath.Join(cacheRoot, "cargo") + "=/cargo"}
	if sdk := execution.Environment.NativeSDK; sdk != nil && sdk.Kind == "windows-msvc" {
		flags = append(flags, "-Ctarget-feature=+crt-static")
	}
	return []string{"CARGO_ENCODED_RUSTFLAGS=" + strings.Join(flags, "\x1f")}
}

// plannedOutputFiles enumerates actual generated outputs. It admits no links,
// external files or stale declared path, and gives native libraries exact
// targets while ordinary runtime data remains shared by the selected package.
func plannedOutputFiles(ctx context.Context, a Artifact, relativeDirectory, target string) (map[string]bool, map[string][]string, error) {
	if err := validPath(relativeDirectory); err != nil {
		return nil, nil, err
	}
	if !strings.HasPrefix(relativeDirectory, plannedBuildPrefix) {
		return nil, nil, fmt.Errorf("build outputs must be in the reserved generated directory")
	}
	root := filepath.Join(a.TreeDir, filepath.FromSlash(relativeDirectory))
	if err := realDirectory(root); err != nil {
		return nil, nil, err
	}
	files := map[string]bool{}
	native := map[string][]string{}
	var total int64
	err := filepath.WalkDir(root, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := checkContext(ctx); err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("generated output contains a link: %s", entry.Name())
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(a.TreeDir, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if err = validPath(rel); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > int64(installer.MaxArchiveEntryBytes) {
			return fmt.Errorf("generated output is not a bounded regular file")
		}
		total += info.Size()
		if total > int64(installer.MaxArchiveExpandedBytes) || len(files) >= installer.MaxArchiveEntries {
			return fmt.Errorf("generated output exceeds package bounds")
		}
		files[rel] = true
		ext := strings.ToLower(filepath.Ext(rel))
		if ext == ".so" || strings.Contains(filepath.Base(name), ".so.") || ext == ".dylib" || ext == ".dll" && !plannedManagedAssembly(name) {
			native[rel] = []string{target}
		} else if ext != ".dll" && hasNativeBinaryHeader(name) {
			native[rel] = []string{target}
		}
		return nil
	})
	return files, native, err
}

// hasNativeBinaryHeader checks whether a regular file begins with a recognized
// ELF, PE, or Mach-O native executable/library header. It reads only 4 bytes
// for non-binary files (scripts, JSON, assets) so scanning remains fast.
func hasNativeBinaryHeader(name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	isELF := magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F'
	isPE := magic[0] == 'M' && magic[1] == 'Z'
	isMachO := (magic[0] == 0xfe && magic[1] == 0xed && magic[2] == 0xfa && magic[3] == 0xcf) ||
		(magic[0] == 0xcf && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe) ||
		(magic[0] == 0xca && magic[1] == 0xfe && magic[2] == 0xba && (magic[3] == 0xbe || magic[3] == 0xbf))
	if !isELF && !isPE && !isMachO {
		return false
	}
	rest, err := io.ReadAll(io.LimitReader(f, (64<<10)-4))
	if err != nil {
		return false
	}
	header := make([]byte, 4+len(rest))
	copy(header, magic[:])
	copy(header[4:], rest)
	proven, err := qdex.NativeTargets(header)
	return err == nil && len(proven) > 0
}

func plannedCompilerFailure(ctx context.Context, err error, detail string) ([]Diagnostic, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return nil, err
	}
	return []Diagnostic{{Code: "compile_failed", Message: compilerFailure(err, detail)}}, nil
}
