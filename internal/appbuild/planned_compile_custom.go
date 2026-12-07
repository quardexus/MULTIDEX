// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/processguard"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const customBuildProtocol = "mdx-stack-adapter/1"

type customBuildRequest struct {
	Protocol    string                   `json:"protocol"`
	Action      string                   `json:"action"`
	Spec        stackmanager.BuildSpec   `json:"spec"`
	Environment stackmanager.Environment `json:"environment"`
	SourceDir   string                   `json:"source_dir"`
	WorkDir     string                   `json:"work_dir"`
	OutputDir   string                   `json:"output_dir"`
	SourceFiles []File                   `json:"source_files"`
}
type customBuildLaunch struct {
	Target      string   `json:"target"`
	Executable  string   `json:"executable,omitempty"`
	Runtime     string   `json:"runtime,omitempty"`
	Entrypoint  string   `json:"entrypoint,omitempty"`
	CWD         string   `json:"cwd,omitempty"`
	Args        []string `json:"args"`
	RuntimeArgs []string `json:"runtime_args,omitempty"`
}
type customBuildResult struct {
	Protocol     string              `json:"protocol"`
	Launches     []customBuildLaunch `json:"launches"`
	RuntimeFiles []string            `json:"runtime_files"`
	NativeFiles  map[string][]string `json:"native_files"`
}
type customBuildRunner func(context.Context, Artifact, PlanExecution, customBuildRequest) ([]byte, error)

func compileCustomPlanned(ctx context.Context, a *Artifact, e PlanExecution) (plannedOutputs, []Diagnostic, error) {
	return compileCustomPlannedWith(ctx, a, e, runCustomPlannedAdapter)
}

func compileCustomPlannedWith(ctx context.Context, a *Artifact, e PlanExecution, run customBuildRunner) (result plannedOutputs, diagnostics []Diagnostic, resultErr error) {
	fail := func(code, message string) (plannedOutputs, []Diagnostic, error) {
		return plannedOutputs{}, []Diagnostic{{Code: code, Message: message}}, nil
	}
	if err := ctx.Err(); err != nil {
		return result, nil, err
	}
	if a == nil || !filepath.IsAbs(a.TreeDir) || e.Provider.Builtin || e.Provider.ID != e.Spec.ProviderID || e.Provider.Version != e.Spec.ProviderVersion || e.Provider.Adapter == nil || !filepath.IsAbs(e.Provider.Adapter.Executable) || len(e.Spec.Targets) == 0 {
		return fail("invalid_build_adapter", "A custom build requires the registered provider, pinned adapter and owned project tree.")
	}
	profileValid := false
	for _, profile := range e.Provider.Profiles {
		if profile.ID == e.Spec.ProfileID && profile.Backend == e.Spec.Backend {
			profileValid = true
			for _, target := range e.Spec.Targets {
				found := false
				for _, capability := range profile.Capabilities {
					found = found || capability.Target == target && (capability.Build == "native" || capability.Build == "cross")
				}
				if !found {
					return fail("target_unavailable", "The registered profile cannot build "+target)
				}
			}
		}
	}
	if !profileValid {
		return fail("unsupported_profile", "Custom build profile is not registered for this project.")
	}
	if err := verifyCustomBuildPins(ctx, e); err != nil {
		if ctx.Err() != nil {
			return result, nil, ctx.Err()
		}
		return fail("adapter_integrity", err.Error())
	}
	work := filepath.Join(a.TreeDir, filepath.FromSlash(plannedBuildPrefix+"custom/work"))
	source := filepath.Join(work, "source")
	relative := plannedBuildPrefix + "custom/publish"
	output := filepath.Join(a.TreeDir, filepath.FromSlash(relative))
	for _, directory := range []string{source, output} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return result, nil, err
		}
	}
	defer func() {
		if err := removeNativePlannedWork(a.TreeDir, work); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	files := []File{}
	for _, file := range a.Files {
		if strings.HasPrefix(strings.ToLower(file.Path), plannedBuildPrefix) {
			continue
		}
		raw, err := readInterpretedSource(ctx, *a, file.Path)
		if err != nil {
			return result, nil, err
		}
		if err = writeFile(ctx, filepath.Join(source, filepath.FromSlash(file.Path)), raw, true); err != nil {
			return result, nil, err
		}
		files = append(files, file)
	}
	request := customBuildRequest{Protocol: customBuildProtocol, Action: "build", Spec: e.Spec, Environment: e.Environment, SourceDir: source, WorkDir: work, OutputDir: output, SourceFiles: files}
	raw, err := run(ctx, *a, e, request)
	if err != nil {
		diagnostics, resultErr = plannedCompilerFailure(ctx, err, "")
		return plannedOutputs{}, diagnostics, resultErr
	}
	if err = verifyCustomBuildPins(ctx, e); err != nil {
		if ctx.Err() != nil {
			return result, nil, ctx.Err()
		}
		return fail("adapter_integrity", err.Error())
	}
	if err = verifyCustomBuildSources(ctx, *a, files); err != nil {
		return fail("source_changed", err.Error())
	}
	var response customBuildResult
	if err = decodeCustomBuildResult(raw, &response); err != nil {
		return fail("invalid_adapter_result", err.Error())
	}
	if response.Protocol != customBuildProtocol {
		return fail("invalid_adapter_result", "Provider returned an unsupported adapter protocol.")
	}
	result, err = validateCustomBuildOutputs(ctx, *a, e, relative, response)
	if err != nil {
		return fail("invalid_build_output", err.Error())
	}
	return result, nil, nil
}

func verifyCustomBuildPins(ctx context.Context, e PlanExecution) error {
	check := func(name, want string) error {
		if !filepath.IsAbs(name) || len(want) != 64 {
			return fmt.Errorf("build adapter requires absolute paths and SHA-256 pins")
		}
		got, _, err := digestRegular(ctx, name, 512<<20)
		if err != nil || got != want {
			return fmt.Errorf("registered adapter or environment changed before/during the build")
		}
		return nil
	}
	if e.Provider.Adapter == nil {
		return fmt.Errorf("custom provider has no adapter")
	}
	if err := check(e.Provider.Adapter.Executable, e.Provider.Adapter.SHA256); err != nil {
		return err
	}
	if e.Environment.Executable != "" {
		if err := check(e.Environment.Executable, e.Environment.SHA256); err != nil {
			return err
		}
	}
	for _, tool := range e.Environment.Tools {
		if err := check(tool.Path, tool.SHA256); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func verifyCustomBuildSources(ctx context.Context, a Artifact, files []File) error {
	if err := realDirectory(a.TreeDir); err != nil {
		return err
	}
	expected := map[string]bool{}
	for _, file := range files {
		expected[file.Path] = true
		if _, err := readInterpretedSource(ctx, a, file.Path); err != nil {
			return err
		}
	}
	return filepath.WalkDir(a.TreeDir, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == a.TreeDir {
			return nil
		}
		rel, err := filepath.Rel(a.TreeDir, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == strings.TrimSuffix(plannedBuildPrefix, "/") {
			return filepath.SkipDir
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("adapter changed source to a link")
		}
		if !entry.IsDir() && !expected[rel] {
			return fmt.Errorf("adapter added an unrecorded source file: %s", rel)
		}
		return nil
	})
}

func validateCustomBuildOutputs(ctx context.Context, a Artifact, e PlanExecution, relative string, response customBuildResult) (plannedOutputs, error) {
	result := plannedOutputs{RuntimeFiles: map[string]bool{}, NativeFiles: map[string][]string{}}
	if err := verifyCustomOutputRoot(a.TreeDir, relative); err != nil {
		return result, err
	}
	actual, detected, err := plannedOutputFiles(ctx, a, relative, "")
	if err != nil {
		return result, err
	}
	targets := map[string]bool{}
	for _, target := range e.Spec.Targets {
		if targets[target] || !stackmanager.ValidTarget(target) {
			return result, fmt.Errorf("invalid or repeated build target")
		}
		targets[target] = true
	}
	if len(response.RuntimeFiles) == 0 || len(response.RuntimeFiles) != len(actual) {
		return result, fmt.Errorf("adapter must list every actual runtime output exactly once")
	}
	seenCase := map[string]bool{}
	for _, name := range response.RuntimeFiles {
		if validPath(name) != nil || name == projectRecipePath || name == "manifest.json" || name == installer.SignatureName {
			return result, fmt.Errorf("adapter output path is invalid or reserved")
		}
		full := path.Join(relative, name)
		key := strings.ToLower(name)
		if seenCase[key] || !actual[full] {
			return result, fmt.Errorf("adapter declared a duplicate, case-colliding or missing output")
		}
		seenCase[key] = true
		result.RuntimeFiles[full] = true
	}
	for name, forTargets := range response.NativeFiles {
		full := path.Join(relative, name)
		if validPath(name) != nil || !actual[full] || len(forTargets) == 0 {
			return result, fmt.Errorf("native output refers to a missing artifact or target")
		}
		seen := map[string]bool{}
		for _, target := range forTargets {
			if !targets[target] || seen[target] {
				return result, fmt.Errorf("native output has an unselected or duplicate target")
			}
			seen[target] = true
		}
		result.NativeFiles[full] = append([]string{}, forTargets...)
	}
	for full := range actual {
		lower := strings.ToLower(full)
		_, native := detected[full]
		if native || strings.HasSuffix(lower, ".node") || strings.HasSuffix(lower, ".pyd") || strings.HasSuffix(lower, ".exe") || strings.Contains(lower, ".so.") {
			if len(result.NativeFiles[full]) == 0 {
				return result, fmt.Errorf("native output requires explicit exact targets: %s", full)
			}
		}
	}
	launchTargets := map[string]bool{}
	for _, launch := range response.Launches {
		if !e.Spec.Backend || !targets[launch.Target] || launchTargets[launch.Target] {
			return result, fmt.Errorf("adapter returned an unexpected or duplicate launch")
		}
		launchTargets[launch.Target] = true
		if len(launch.Args)+len(launch.RuntimeArgs) > 128 {
			return result, fmt.Errorf("adapter argv exceeds its bound")
		}
		for _, arg := range append(append([]string{}, launch.Args...), launch.RuntimeArgs...) {
			if len(arg) > 16384 || strings.ContainsRune(arg, 0) {
				return result, fmt.Errorf("adapter argv is invalid")
			}
		}
		cwd := launch.CWD
		if cwd == "" {
			cwd = "."
		}
		if cwd != "." && validPath(cwd) != nil {
			return result, fmt.Errorf("adapter working directory escapes its output")
		}
		cwdPath := path.Join(relative, cwd)
		if err := realDirectory(filepath.Join(a.TreeDir, filepath.FromSlash(cwdPath))); err != nil {
			return result, fmt.Errorf("adapter working directory does not exist")
		}
		if cwd != "." {
			found := false
			for name := range actual {
				found = found || strings.HasPrefix(name, cwdPath+"/")
			}
			if !found {
				return result, fmt.Errorf("adapter working directory has no packaged artifacts")
			}
		}
		out := plannedLaunch{Target: launch.Target, CWD: cwdPath, Args: append([]string{}, launch.Args...), RuntimeArgs: append([]string{}, launch.RuntimeArgs...)}
		if launch.Executable != "" {
			if launch.Runtime != "" || launch.Entrypoint != "" || len(launch.RuntimeArgs) != 0 || validPath(launch.Executable) != nil {
				return result, fmt.Errorf("native launch must name exactly one executable artifact")
			}
			out.Executable = path.Join(relative, launch.Executable)
			if !actual[out.Executable] {
				return result, fmt.Errorf("native launch artifact is missing")
			}
			binaryTargets, err := customBinaryTargets(filepath.Join(a.TreeDir, filepath.FromSlash(out.Executable)))
			if err != nil {
				return result, err
			}
			if !containsNativeString(binaryTargets, launch.Target) {
				return result, fmt.Errorf("native executable format differs from its declared target")
			}
			if !containsNativeString(result.NativeFiles[out.Executable], launch.Target) {
				return result, fmt.Errorf("native launch needs an explicit target artifact")
			}
			if launch.Target[:strings.IndexByte(launch.Target, '-')] != "windows" {
				if err := os.Chmod(filepath.Join(a.TreeDir, filepath.FromSlash(out.Executable)), 0700); err != nil {
					return result, err
				}
			}
		} else {
			if launch.Runtime != e.Spec.ProviderID || validPath(launch.Entrypoint) != nil || e.Environment.Executable == "" {
				return result, fmt.Errorf("interpreted launch must use the selected provider runtime and an artifact entrypoint")
			}
			out.Runtime = launch.Runtime
			out.Entrypoint = path.Join(relative, launch.Entrypoint)
			if !actual[out.Entrypoint] {
				return result, fmt.Errorf("runtime entrypoint is missing")
			}
			if nativeTargets := result.NativeFiles[out.Entrypoint]; len(nativeTargets) > 0 && !containsNativeString(nativeTargets, launch.Target) {
				return result, fmt.Errorf("runtime entrypoint does not support its launch target")
			}
		}
		result.Launches = append(result.Launches, out)
	}
	if e.Spec.Backend && len(launchTargets) != len(targets) {
		return result, fmt.Errorf("adapter did not return one launch per selected target")
	}
	return result, nil
}

func verifyCustomOutputRoot(root, relative string) error {
	if !filepath.IsAbs(root) || validPath(relative) != nil || !strings.HasPrefix(relative, plannedBuildPrefix) {
		return fmt.Errorf("adapter output root is not owned by this build")
	}
	current := root
	if err := realDirectory(current); err != nil {
		return err
	}
	for _, part := range strings.Split(relative, "/") {
		current = filepath.Join(current, part)
		if err := realDirectory(current); err != nil {
			return fmt.Errorf("adapter output path contains a link or non-directory: %w", err)
		}
	}
	return nil
}

func customBinaryTargets(name string) ([]string, error) {
	if file, err := pe.Open(name); err == nil {
		defer file.Close()
		arch := map[uint16]string{pe.IMAGE_FILE_MACHINE_AMD64: "amd64", pe.IMAGE_FILE_MACHINE_ARM64: "arm64"}[file.Machine]
		if arch != "" {
			return []string{"windows-" + arch}, nil
		}
	}
	if file, err := elf.Open(name); err == nil {
		defer file.Close()
		arch := map[elf.Machine]string{elf.EM_X86_64: "amd64", elf.EM_AARCH64: "arm64"}[file.Machine]
		if arch != "" && (file.Type == elf.ET_EXEC || file.Type == elf.ET_DYN) {
			return []string{"linux-" + arch}, nil
		}
	}
	if file, err := macho.Open(name); err == nil {
		defer file.Close()
		arch := map[macho.Cpu]string{macho.CpuAmd64: "amd64", macho.CpuArm64: "arm64"}[file.Cpu]
		if arch != "" && file.Type == macho.TypeExec {
			return []string{"darwin-" + arch}, nil
		}
	}
	if file, err := macho.OpenFat(name); err == nil {
		defer file.Close()
		result := []string{}
		for _, arch := range file.Arches {
			cpu := map[macho.Cpu]string{macho.CpuAmd64: "amd64", macho.CpuArm64: "arm64"}[arch.Cpu]
			if cpu != "" && arch.Type == macho.TypeExec {
				result = append(result, "darwin-"+cpu)
			}
		}
		if len(result) > 0 {
			return result, nil
		}
	}
	return nil, fmt.Errorf("adapter executable has no supported native OS/architecture header")
}

type customAdapterOutput struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (o *customAdapterOutput) Write(data []byte) (int, error) {
	n := len(data)
	remaining := o.limit - o.Len()
	if remaining < n {
		o.overflow = true
	}
	if remaining > 0 {
		if remaining > n {
			remaining = n
		}
		_, _ = o.Buffer.Write(data[:remaining])
	}
	return n, nil
}

func runCustomPlannedAdapter(ctx context.Context, a Artifact, e PlanExecution, request customBuildRequest) ([]byte, error) {
	if err := verifyCustomBuildPins(ctx, e); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	if len(raw) > 8<<20 {
		return nil, fmt.Errorf("adapter build request exceeds its bound")
	}
	root := plannedCacheRoot(a, e)
	for _, part := range []string{"", "home", "temp"} {
		if err := os.MkdirAll(filepath.Join(root, part), 0700); err != nil {
			return nil, err
		}
	}
	env, err := plannedBuildEnvironment(e, root)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	command := exec.Command(e.Provider.Adapter.Executable, e.Provider.Adapter.Arguments...)
	command.Dir = request.WorkDir
	command.Env = env
	command.Stdin = bytes.NewReader(raw)
	stdout := &customAdapterOutput{limit: 1 << 20}
	stderr := &customAdapterOutput{limit: 64 << 10}
	command.Stdout = stdout
	command.Stderr = stderr
	if err := processguard.Run(ctx, command); err != nil {
		return nil, err
	}
	if stdout.overflow || stderr.overflow {
		return nil, fmt.Errorf("adapter build output exceeded its bound")
	}
	return append([]byte{}, stdout.Bytes()...), nil
}

func decodeCustomBuildResult(raw []byte, dst *customBuildResult) error {
	return decodeBoundedBuildJSON(raw, dst)
}

// Shared by adapter receipts and authored provider metadata: duplicate keys
// must not acquire different meanings at build time and installation time.
func decodeBoundedBuildJSON(raw []byte, dst any) error {
	if len(raw) == 0 || len(raw) > 1<<20 {
		return fmt.Errorf("adapter result exceeds its bound")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var value func(int) error
	value = func(depth int) error {
		if depth > 64 {
			return fmt.Errorf("adapter JSON nesting exceeds its bound")
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, compound := token.(json.Delim)
		if !compound {
			return nil
		}
		switch delimiter {
		case '{':
			keys := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				name = strings.ToLower(name)
				if !ok || keys[name] {
					return fmt.Errorf("adapter result contains duplicate keys")
				}
				keys[name] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("invalid adapter JSON delimiter")
		}
		_, err = decoder.Token()
		return err
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("adapter must return exactly one JSON object")
	}
	decoder = json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}
