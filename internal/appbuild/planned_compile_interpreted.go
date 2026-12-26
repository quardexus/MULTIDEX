// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	esbuild "github.com/evanw/esbuild/pkg/api"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

type interpretedRunner func(context.Context, Artifact, PlanExecution, string, ...string) (string, error)

func compileInterpretedPlanned(ctx context.Context, _ *Workspace, a *Artifact, execution PlanExecution) (plannedOutputs, []Diagnostic, error) {
	if !execution.Provider.Builtin && !strings.HasPrefix(execution.Spec.ProviderID, "multidex.") {
		return compileCustomPlanned(ctx, a, execution)
	}
	return compileInterpretedPlannedWith(ctx, a, execution, runPlannedCommand)
}

// Authored files are never passed to dependency installers as a writable project.
// The private publish tree retains executable scripts even when sources are omitted.
func compileInterpretedPlannedWith(ctx context.Context, a *Artifact, execution PlanExecution, run interpretedRunner) (result plannedOutputs, diagnostics []Diagnostic, resultErr error) {
	fail := func(code, message string) (plannedOutputs, []Diagnostic, error) {
		return plannedOutputs{}, []Diagnostic{{Code: code, Message: message}}, nil
	}
	if err := ctx.Err(); err != nil {
		return result, nil, err
	}
	if a == nil || !filepath.IsAbs(a.TreeDir) || !filepath.IsAbs(execution.Environment.Executable) || len(execution.Spec.Targets) == 0 || !stackmanager.ValidTarget(execution.Environment.Target) || qdex.ContainerTarget(execution.Environment.Target) {
		return fail("target_unavailable", "An interpreted build requires at least one exact target and a pinned host environment.")
	}
	seenTargets := map[string]bool{}
	foreignTargets := []string{}
	for _, target := range execution.Spec.Targets {
		if !stackmanager.ValidTarget(target) || qdex.ContainerTarget(target) || seenTargets[target] {
			return fail("invalid_build_plan", "Interpreted build targets must be exact, unique OS/architecture pairs.")
		}
		seenTargets[target] = true
		if target != execution.Environment.Target {
			foreignTargets = append(foreignTargets, target)
		}
	}
	provider := execution.Spec.ProviderID
	composer := provider == "multidex.php" && execution.Spec.ProfileID == "multidex.php/composer-http"
	if (!composer && execution.Spec.ProfileID != provider+"/http") || (provider != "multidex.node" && provider != "multidex.python" && provider != "multidex.php") {
		return fail("unsupported_profile", "No interpreted compiler adapter is registered for this profile.")
	}
	entry := execution.Spec.Entrypoint
	if entry == "" || entry == "." {
		entry = map[string]string{"multidex.node": "server.js", "multidex.python": "server.py", "multidex.php": "router.php"}[provider]
	}
	if err := validPath(entry); err != nil {
		return fail("invalid_entrypoint", err.Error())
	}
	if _, ok := fileByPath(*a, entry); !ok {
		return fail("missing_build_source", "The selected entrypoint is not in the captured source: "+entry)
	}
	if problem := interpretedPreflight(ctx, *a, execution, entry); problem != nil {
		if ctx.Err() != nil {
			return result, nil, ctx.Err()
		}
		return result, []Diagnostic{*problem}, nil
	}
	buildDirKey := execution.Spec.Targets[0]
	if len(execution.Spec.Targets) > 1 {
		buildDirKey = "portable"
		if execution.PreserveBase != nil && artifactHasPrefix(*execution.PreserveBase, plannedBuildPrefix+"portable/") {
			buildDirKey = "portable-" + execution.Environment.Target
		}
	}
	relative := plannedBuildPrefix + buildDirKey + "/publish"
	publish := filepath.Join(a.TreeDir, filepath.FromSlash(relative))
	work, err := plannedWork(*a, execution, buildDirKey)
	if err != nil {
		return result, nil, err
	}
	defer discardScratch(work)
	if err := os.MkdirAll(publish, 0700); err != nil {
		return result, nil, err
	}
	for _, file := range a.Files {
		if strings.HasPrefix(file.Path, "_vendor/") || strings.HasPrefix(path.Base(file.Path), "_mdx_") {
			return fail("reserved_build_path", "The _vendor and _mdx_ paths are reserved for generated runtime files.")
		}
		if !interpretedRuntimeSource(file.Path) {
			continue
		}
		raw, err := readInterpretedSource(ctx, *a, file.Path)
		if err != nil {
			return result, nil, err
		}
		if err = writeFile(ctx, filepath.Join(publish, filepath.FromSlash(file.Path)), raw, true); err != nil {
			return result, nil, err
		}
	}
	// Reusing the pinned command runner with a private cwd prevents npm/pip from
	// editing the authored tree. Shared caches remain outside the indexed tree.
	build := *a
	build.TreeDir = publish
	command := func(program string, args ...string) (string, error) {
		return run(ctx, build, execution, program, args...)
	}
	baseLaunch := plannedLaunch{Runtime: strings.TrimPrefix(provider, "multidex."), CWD: relative}
	var detail string
	switch provider {
	case "multidex.node":
		baseLaunch.Entrypoint, detail, err = compilePlannedNode(ctx, *a, execution, entry, relative, command)
	case "multidex.python":
		baseLaunch.Entrypoint, detail, err = compilePlannedPython(ctx, *a, execution, entry, relative, work, command)
		baseLaunch.RuntimeArgs = []string{"-I"}
	case "multidex.php":
		if composer {
			detail, err = compilePlannedComposer(ctx, *a, execution, relative, work, command)
		}
		if err != nil {
			break
		}
		baseLaunch.Entrypoint, detail, err = compilePlannedPHP(ctx, *a, execution, entry, relative, command)
		baseLaunch.RuntimeArgs = []string{"-S", "127.0.0.1:${PORT}", "-t", "."}
	}
	if err != nil {
		diagnostics, resultErr = plannedCompilerFailure(ctx, err, detail)
		return plannedOutputs{}, diagnostics, resultErr
	}
	files, native, err := plannedOutputFiles(ctx, *a, relative, execution.Environment.Target)
	if err != nil {
		return fail("invalid_build_output", err.Error())
	}
	if !files[baseLaunch.Entrypoint] {
		return fail("missing_build_output", "The interpreted adapter produced no launch artifact.")
	}
	for name := range files {
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".node") || strings.HasSuffix(lower, ".pyd") || strings.HasSuffix(lower, ".exe") || strings.HasSuffix(lower, ".so") || strings.Contains(lower, ".so.") || strings.HasSuffix(lower, ".dll") || strings.HasSuffix(lower, ".dylib") {
			native[name] = []string{execution.Environment.Target}
		}
	}
	if len(native) > 0 && len(foreignTargets) > 0 {
		offending := make([]string, 0, len(native))
		for name := range native {
			offending = append(offending, strings.TrimPrefix(name, relative+"/"))
		}
		sort.Strings(offending)
		shown := offending
		if len(shown) > 3 {
			shown = append(shown[:3], fmt.Sprintf("+%d more", len(offending)-3))
		}
		return fail("native_dependency_cross_target", fmt.Sprintf("Cannot package cross-platform interpreted targets (%s) on %s because the build output contains native binaries (%s). Build only for %s on this host, then add other OS targets on those hosts from the included sources.", strings.Join(foreignTargets, ", "), execution.Environment.Target, strings.Join(shown, ", "), execution.Environment.Target))
	}
	launches := make([]plannedLaunch, 0, len(execution.Spec.Targets))
	for _, target := range execution.Spec.Targets {
		entryLaunch := baseLaunch
		entryLaunch.Target = target
		entryLaunch.RuntimeArgs = append([]string(nil), baseLaunch.RuntimeArgs...)
		entryLaunch.Args = append([]string(nil), baseLaunch.Args...)
		launches = append(launches, entryLaunch)
	}
	return plannedOutputs{Launches: launches, RuntimeFiles: files, NativeFiles: native}, nil, nil
}

func artifactHasPrefix(a Artifact, prefix string) bool {
	for _, f := range a.Files {
		if strings.HasPrefix(f.Path, prefix) {
			return true
		}
	}
	return false
}

func interpretedRuntimeSource(name string) bool {
	if name == "manifest.json" || name == ".multidex-project.json" || name == installer.SignatureName || strings.HasPrefix(strings.ToLower(name), plannedBuildPrefix) {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(name), "/") {
		switch part {
		case ".git", ".venv", "venv", "__pycache__", ".pytest_cache", ".mypy_cache", ".npm", ".cache", "node_modules":
			return false
		}
	}
	return true
}

func readInterpretedSource(ctx context.Context, a Artifact, name string) ([]byte, error) {
	file, ok := fileByPath(a, name)
	if !ok || validPath(name) != nil {
		return nil, fmt.Errorf("file is not part of the captured source: %s", name)
	}
	absolute := filepath.Join(a.TreeDir, filepath.FromSlash(name))
	current := a.TreeDir
	for _, part := range strings.Split(name, "/") {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("source path contains a link")
		}
	}
	raw, err := readRegular(ctx, absolute, int64(installer.MaxArchiveEntryBytes))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != file.Bytes || digestBytes(raw) != file.SHA256 {
		return nil, fmt.Errorf("captured source changed: %s", name)
	}
	return raw, nil
}

func interpretedPreflight(ctx context.Context, a Artifact, e PlanExecution, entry string) *Diagnostic {
	fail := func(code, text string) *Diagnostic { return &Diagnostic{Code: code, Message: text} }
	for _, file := range a.Files {
		if file.Path == "npm-shrinkwrap.json" {
			return fail("dependency_lock_required", "This profile uses package-lock.json only; remove npm-shrinkwrap.json, which overrides that lock in npm.")
		}
		if path.Base(file.Path) == ".npmrc" {
			return fail("dependency_configuration_unsupported", "Project npm configuration is not used by the locked HTTP profile. Declare HTTPS registry dependencies in package-lock.json.")
		}
		if strings.Contains("/"+file.Path+"/", "/node_modules/") || strings.Contains("/"+file.Path+"/", "/.venv/") {
			return fail("dependency_source_unsupported", "Submit dependency locks and source files; generated node_modules and virtual environments are prepared by the host.")
		}
	}
	switch e.Spec.ProviderID {
	case "multidex.node":
		major, _ := strconv.Atoi(strings.Split(strings.TrimPrefix(e.Environment.Version, "v"), ".")[0])
		if major < 18 {
			return fail("native_sdk_required", "The managed Node HTTP profile requires Node 18 or newer and npm 7 or newer for its locked build contract.")
		}
		if !strings.Contains("|.js|.mjs|.cjs|.jsx|.ts|.mts|.cts|.tsx|", "|"+path.Ext(entry)+"|") {
			return fail("invalid_entrypoint", "Select a JavaScript or TypeScript entrypoint.")
		}
		if _, ok := fileByPath(a, "package.json"); ok {
			if err := preflightNodeLocks(ctx, a, e.Spec.Targets); err != nil {
				return fail("dependency_lock_required", err.Error())
			}
		}
		for _, file := range a.Files {
			if path.Base(file.Path) != "tsconfig.json" {
				continue
			}
			raw, err := readInterpretedSource(ctx, a, file.Path)
			var config map[string]json.RawMessage
			if err != nil || json.Unmarshal(relaxedJSON(raw), &config) != nil {
				return fail("unsupported_tsconfig", "Use a self-contained JSON tsconfig.json for this profile.")
			}
			if _, extends := config["extends"]; extends {
				return fail("unsupported_tsconfig", "Inline tsconfig compiler options; extends may read outside the captured project.")
			}
		}
	case "multidex.python":
		if path.Ext(entry) != ".py" {
			return fail("invalid_entrypoint", "Select a Python .py entrypoint.")
		}
		_, locked := fileByPath(a, "requirements.lock")
		for _, name := range []string{"requirements.txt", "pyproject.toml", "poetry.lock", "uv.lock", "Pipfile", "setup.py", "setup.cfg"} {
			if _, ok := fileByPath(a, name); ok && !locked {
				return fail("dependency_lock_required", "Export the complete runtime dependencies as requirements.lock with exact versions and SHA-256 hashes.")
			}
		}
		if locked {
			raw, err := readInterpretedSource(ctx, a, "requirements.lock")
			if err != nil {
				return fail("dependency_lock_required", err.Error())
			}
			if err = preflightPythonLock(string(raw)); err != nil {
				return fail("dependency_lock_required", err.Error())
			}
		}
	case "multidex.php":
		if path.Ext(entry) != ".php" {
			return fail("invalid_entrypoint", "Select a PHP router entrypoint.")
		}
		if e.Spec.ProfileID == "multidex.php/composer-http" {
			if _, err := preflightComposer(ctx, a, e); err != nil {
				return fail("dependency_preparation_required", err.Error()+" Stage this exact source draft, then call apps.dependencies with base_ref, plan_ref and plan_revision; build the returned draft_ref. Existing locks are preserved unless refresh:true is explicitly requested.")
			}
			return nil
		}
		for _, file := range a.Files {
			if path.Base(file.Path) == "composer.json" || path.Base(file.Path) == "composer.lock" || strings.HasPrefix(file.Path, "vendor/") {
				return fail("dependency_preparation_required", "This PHP profile accepts dependency-free projects. Select multidex.php/composer-http, prepare its pinned environment, stage the project and call apps.dependencies with its exact base_ref, plan_ref and plan_revision. An arbitrary vendor directory is not proof of a locked install.")
			}
		}
	}
	return nil
}

type nodePackageSpec struct {
	Type         string            `json:"type"`
	Dependencies map[string]string `json:"dependencies"`
	Optional     map[string]string `json:"optionalDependencies"`
	Dev          map[string]string `json:"devDependencies"`
	Workspaces   json.RawMessage   `json:"workspaces"`
}

func preflightNodeLocks(ctx context.Context, a Artifact, targets []string) error {
	raw, err := readInterpretedSource(ctx, a, "package.json")
	if err != nil {
		return err
	}
	var manifest nodePackageSpec
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if len(manifest.Workspaces) != 0 && string(manifest.Workspaces) != "null" {
		return fmt.Errorf("npm workspaces require a separate verified profile")
	}
	for _, dependencies := range []map[string]string{manifest.Dependencies, manifest.Optional, manifest.Dev} {
		for _, version := range dependencies {
			lower := strings.ToLower(version)
			if strings.ContainsAny(lower, "/:\\#") || strings.HasPrefix(lower, ".") {
				return fmt.Errorf("local, workspace, URL and Git dependency specifications are not supported; use registry versions pinned by the lock")
			}
		}
	}
	if len(manifest.Dependencies)+len(manifest.Optional)+len(manifest.Dev) == 0 {
		if _, ok := fileByPath(a, "package-lock.json"); !ok {
			return nil
		}
	}
	raw, err = readInterpretedSource(ctx, a, "package-lock.json")
	if err != nil {
		return fmt.Errorf("include package-lock.json (lockfileVersion 2 or 3) for npm ci: %w", err)
	}
	var lock struct {
		Version  int `json:"lockfileVersion"`
		Packages map[string]struct {
			Resolved   string          `json:"resolved"`
			Integrity  string          `json:"integrity"`
			Link       bool            `json:"link"`
			Install    bool            `json:"hasInstallScript"`
			Dev        bool            `json:"dev"`
			Optional   bool            `json:"optional"`
			OS         []string        `json:"os"`
			Workspaces json.RawMessage `json:"workspaces"`
		} `json:"packages"`
	}
	if json.Unmarshal(raw, &lock) != nil || (lock.Version != 2 && lock.Version != 3) || lock.Packages == nil {
		return fmt.Errorf("package-lock.json must contain a version 2 or 3 packages map")
	}
	for name, pkg := range lock.Packages {
		if pkg.Link || len(pkg.Workspaces) > 0 && string(pkg.Workspaces) != "null" {
			return fmt.Errorf("linked packages and workspaces are not supported by this profile")
		}
		if name == "" {
			continue
		}
		if validPath(name) != nil || !strings.HasPrefix(name, "node_modules/") {
			return fmt.Errorf("lock package path escapes node_modules")
		}
		address, err := url.Parse(pkg.Resolved)
		if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil || address.Fragment != "" {
			return fmt.Errorf("every locked package requires an HTTPS archive without URL credentials")
		}
		if !validNodeIntegrity(pkg.Integrity) {
			return fmt.Errorf("every locked package requires a valid SHA-256 or SHA-512 integrity value")
		}
		// npm ci --omit=dev installs neither of these two.
		if pkg.Install && !pkg.Dev && !(pkg.Optional && npmSkips(pkg.OS, targets)) {
			return fmt.Errorf("the locked dependency %s requires an install script, which this profile does not run; replace it or prepare its native artifacts with a dedicated build profile", strings.TrimPrefix(name, "node_modules/"))
		}
	}
	return nil
}

// npmSkips reports whether npm leaves out a package for these systems on every
// target.
func npmSkips(systems, targets []string) bool {
	if len(systems) == 0 {
		return false
	}
	for _, target := range targets {
		system, _, _ := strings.Cut(strings.TrimPrefix(target, "docker-"), "-")
		if system == "windows" {
			system = "win32"
		}
		excluded := slices.Contains(systems, "!"+system)
		named := slices.ContainsFunc(systems, func(name string) bool { return !strings.HasPrefix(name, "!") })
		if !excluded && (!named || slices.Contains(systems, system)) {
			return false
		}
	}
	return true
}

func validNodeIntegrity(value string) bool {
	for _, token := range strings.Fields(value) {
		algorithm, hash, ok := strings.Cut(token, "-")
		n := map[string]int{"sha256": 32, "sha512": 64}[algorithm]
		decoded, err := base64.StdEncoding.DecodeString(hash)
		if ok && n > 0 && err == nil && len(decoded) == n {
			return true
		}
	}
	return false
}

func verifyInterpretedCompanion(ctx context.Context, e PlanExecution, name string) (string, error) {
	tool, ok := e.Environment.Tools[name]
	if !ok || !filepath.IsAbs(tool.Path) || tool.SHA256 == "" {
		return "", fmt.Errorf("the selected environment requires pinned %s", name)
	}
	digest, _, err := digestRegular(ctx, tool.Path, 512<<20)
	if err != nil || digest != tool.SHA256 {
		return "", fmt.Errorf("pinned companion %s changed before execution", name)
	}
	return tool.Path, nil
}

func compilePlannedNode(ctx context.Context, a Artifact, e PlanExecution, entry, relative string, run nativeCommand) (string, string, error) {
	return compilePlannedNodeSource(ctx, a, e, entry, relative, run, true)
}

// Container preparation transpiles with the embedded parser, then runs the
// dependency install and Node syntax check inside the selected image.
func compilePlannedNodeSource(ctx context.Context, a Artifact, e PlanExecution, entry, relative string, run nativeCommand, dependencies bool) (string, string, error) {
	publish := filepath.Join(a.TreeDir, filepath.FromSlash(relative))
	if _, locked := fileByPath(a, "package-lock.json"); locked && dependencies {
		npm, err := verifyInterpretedCompanion(ctx, e, "npm_cli")
		if err != nil {
			return "", "", err
		}
		version, err := run(e.Environment.Executable, npm, "--version")
		if err != nil {
			return "", version, err
		}
		major, _ := strconv.Atoi(strings.Split(strings.TrimSpace(version), ".")[0])
		if major < 7 {
			return "", "", fmt.Errorf("locked dependency preparation requires npm 7 or newer")
		}
		detail, err := run(e.Environment.Executable, npm, "ci", "--ignore-scripts", "--bin-links=false", "--omit=dev", "--no-audit", "--no-fund", "--userconfig="+os.DevNull)
		if err != nil {
			return "", detail, err
		}
		if _, err = verifyInterpretedCompanion(ctx, e, "npm_cli"); err != nil {
			return "", "", err
		}
	}
	for _, file := range a.Files {
		if !interpretedRuntimeSource(file.Path) {
			continue
		}
		digest, size, err := digestRegular(ctx, filepath.Join(publish, filepath.FromSlash(file.Path)), int64(installer.MaxArchiveEntryBytes))
		if err != nil || digest != file.SHA256 || size != file.Bytes {
			return "", "", fmt.Errorf("dependency preparation changed captured source: %s", file.Path)
		}
	}
	format := esbuild.FormatCommonJS
	ext := ".cjs"
	var manifest nodePackageSpec
	if raw, err := readInterpretedSource(ctx, a, "package.json"); err == nil {
		_ = json.Unmarshal(raw, &manifest)
	}
	if manifest.Type == "module" || path.Ext(entry) == ".mjs" || path.Ext(entry) == ".mts" {
		format, ext = esbuild.FormatESModule, ".mjs"
	}
	output := path.Join(path.Dir(entry), "_mdx_entry"+ext)
	if _, exists := fileByPath(a, output); exists {
		return "", "", fmt.Errorf("reserved generated launch file already exists: %s", output)
	}
	config := "{}"
	if raw, err := readInterpretedSource(ctx, a, "tsconfig.json"); err == nil {
		config = string(raw)
	}
	allowed := map[string]bool{}
	for _, f := range a.Files {
		if interpretedRuntimeSource(f.Path) {
			allowed[filepath.Clean(filepath.Join(publish, filepath.FromSlash(f.Path)))] = true
		}
	}
	guard := esbuild.Plugin{Name: "captured-project-only", Setup: func(build esbuild.PluginBuild) {
		build.OnResolve(esbuild.OnResolveOptions{Filter: ".*"}, func(args esbuild.OnResolveArgs) (esbuild.OnResolveResult, error) {
			if strings.HasPrefix(args.Path, ".") || filepath.IsAbs(args.Path) || strings.Contains(args.Path, "\\") || strings.Contains(args.Path, ":") && !strings.HasPrefix(args.Path, "node:") {
				candidate := args.Path
				if !filepath.IsAbs(candidate) {
					candidate = filepath.Join(args.ResolveDir, filepath.FromSlash(candidate))
				}
				rel, err := filepath.Rel(publish, candidate)
				if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
					return esbuild.OnResolveResult{}, fmt.Errorf("JavaScript import escapes the captured project")
				}
			}
			return esbuild.OnResolveResult{}, nil
		})
		build.OnLoad(esbuild.OnLoadOptions{Filter: ".*"}, func(args esbuild.OnLoadArgs) (esbuild.OnLoadResult, error) {
			if !allowed[filepath.Clean(args.Path)] {
				return esbuild.OnLoadResult{}, fmt.Errorf("JavaScript import is outside the captured project: %s", filepath.Base(args.Path))
			}
			return esbuild.OnLoadResult{}, nil
		})
	}}
	build, contextErr := esbuild.Context(esbuild.BuildOptions{AbsWorkingDir: publish, EntryPoints: []string{filepath.Join(publish, filepath.FromSlash(entry))}, Outfile: filepath.Join(publish, filepath.FromSlash(output)), Bundle: true, Packages: esbuild.PackagesExternal, Platform: esbuild.PlatformNode, Format: format, Target: esbuild.ES2022, TsconfigRaw: config, Write: false, Metafile: true, PreserveSymlinks: true, LogLevel: esbuild.LogLevelSilent, Plugins: []esbuild.Plugin{guard}})
	if contextErr != nil {
		return "", "", contextErr
	}
	defer build.Dispose()
	stop := context.AfterFunc(ctx, build.Cancel)
	defer stop()
	compiled := build.Rebuild()
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if len(compiled.Errors) > 0 {
		return "", "", fmt.Errorf("Node bundle: %s", bundleMessage(compiled.Errors[0]))
	}
	transpile := path.Ext(entry) == ".ts" || path.Ext(entry) == ".tsx" || path.Ext(entry) == ".mts" || path.Ext(entry) == ".cts" || path.Ext(entry) == ".jsx"
	if transpile && len(compiled.Warnings) > 0 {
		return "", "", fmt.Errorf("Node bundle needs correction: %s", bundleMessage(compiled.Warnings[0]))
	}
	if len(compiled.OutputFiles) != 1 {
		return "", "", fmt.Errorf("Node profile expects one executable bundle; place frontend assets in the application tree")
	}
	if err := validateNodeImports(compiled.Metafile, manifest); err != nil {
		return "", "", err
	}
	if !transpile {
		detail, err := run(e.Environment.Executable, "--check", filepath.Join(publish, filepath.FromSlash(entry)))
		return path.Join(relative, entry), detail, err
	}
	if err := writeFile(ctx, filepath.Join(publish, filepath.FromSlash(output)), compiled.OutputFiles[0].Contents, true); err != nil {
		return "", "", err
	}
	detail, err := run(e.Environment.Executable, "--check", filepath.Join(publish, filepath.FromSlash(output)))
	if err == nil {
		// The bundle is executable JavaScript. TypeScript inputs are retained in
		// the source snapshot, not mislabelled as necessary runtime artifacts.
		for _, file := range a.Files {
			switch path.Ext(file.Path) {
			case ".ts", ".tsx", ".mts", ".cts":
				if removeErr := os.Remove(filepath.Join(publish, filepath.FromSlash(file.Path))); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
					return "", "", removeErr
				}
			}
		}
	}
	return path.Join(relative, output), detail, err
}

func bundleMessage(message esbuild.Message) string {
	if at := message.Location; at != nil {
		return fmt.Sprintf("%s:%d:%d: %s", at.File, at.Line, at.Column+1, message.Text)
	}
	return message.Text
}

func validateNodeImports(metadata string, manifest nodePackageSpec) error {
	var meta struct {
		Outputs map[string]struct {
			Imports []struct {
				Path     string
				External bool
			}
		}
	}
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		return err
	}
	builtins := " assert async_hooks buffer child_process cluster console constants crypto dgram diagnostics_channel dns domain events fs http http2 https inspector module net os path perf_hooks process punycode querystring readline repl stream string_decoder sys timers tls trace_events tty url util v8 vm wasi worker_threads zlib "
	for _, output := range meta.Outputs {
		for _, item := range output.Imports {
			if !item.External {
				continue
			}
			name := item.Path
			if strings.HasPrefix(name, "node:") {
				continue
			}
			parts := strings.Split(name, "/")
			if strings.Contains(builtins, " "+parts[0]+" ") {
				continue
			}
			root := parts[0]
			if strings.HasPrefix(root, "@") && len(parts) > 1 {
				root += "/" + parts[1]
			}
			if manifest.Dependencies[root] == "" && manifest.Optional[root] == "" {
				return fmt.Errorf("runtime import %s is not a declared locked production dependency", root)
			}
		}
	}
	return nil
}

var pythonLockedRequirement = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*(?:\[[A-Za-z0-9_,.-]+\])?==[A-Za-z0-9][A-Za-z0-9.!+_-]*(?:\s*;[^\r\n]+)?$`)
var pythonHashArgument = regexp.MustCompile(`(?:^|\s)--hash=sha256:[a-fA-F0-9]{64}(?:\s|$)`)

func preflightPythonLock(raw string) error {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\\\n", " ")
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if before, _, ok := strings.Cut(line, " #"); ok {
			line = strings.TrimSpace(before)
		}
		if !pythonHashArgument.MatchString(line) {
			return fmt.Errorf("each requirements.lock entry needs an exact version and SHA-256 archive hash")
		}
		parts := strings.Split(line, "--hash=")
		if !pythonLockedRequirement.MatchString(strings.TrimSpace(parts[0])) {
			return fmt.Errorf("requirements.lock accepts registry packages pinned with ==; recursive files, URLs and pip options are not allowed")
		}
		for _, hash := range parts[1:] {
			if !regexp.MustCompile(`^sha256:[a-fA-F0-9]{64}$`).MatchString(strings.TrimSpace(hash)) {
				return fmt.Errorf("invalid or extra option in requirements.lock hash list")
			}
		}
	}
	return nil
}

func compilePlannedPython(ctx context.Context, a Artifact, e PlanExecution, entry, relative, work string, run nativeCommand) (string, string, error) {
	publish := filepath.Join(a.TreeDir, filepath.FromSlash(relative))
	if _, locked := fileByPath(a, "requirements.lock"); locked {
		if _, err := verifyInterpretedCompanion(ctx, e, "pip_module"); err != nil {
			return "", "", err
		}
		detail, err := run(e.Environment.Executable, "-I", "-m", "pip", "--isolated", "install", "--require-hashes", "--only-binary=:all:", "--no-compile", "--no-warn-script-location", "--target", filepath.Join(publish, "_vendor"), "-r", filepath.Join(publish, "requirements.lock"))
		if err != nil {
			return "", detail, err
		}
		if _, err = verifyInterpretedCompanion(ctx, e, "pip_module"); err != nil {
			return "", "", err
		}
		// Console commands of libraries: they start the Python of this computer.
		if err = removeScratch(filepath.Join(publish, "_vendor", "bin")); err != nil {
			return "", "", err
		}
	}
	sources := []string{}
	for _, file := range a.Files {
		if interpretedRuntimeSource(file.Path) && strings.HasSuffix(strings.ToLower(file.Path), ".py") {
			sources = append(sources, filepath.Join(publish, filepath.FromSlash(file.Path)))
		}
	}
	sort.Strings(sources)
	input, _ := json.Marshal(sources)
	list := filepath.Join(work, "python-sources.json")
	if err := writeFile(ctx, list, input, true); err != nil {
		return "", "", err
	}
	check := "import json,py_compile,sys,os; files=json.load(open(sys.argv[1],encoding='utf-8')); [py_compile.compile(f,cfile=os.path.join(sys.argv[2],str(i)+'.pyc'),doraise=True) for i,f in enumerate(files)]"
	detail, err := run(e.Environment.Executable, "-I", "-c", check, list, work)
	if err != nil {
		return "", detail, err
	}
	output := path.Join(relative, "_mdx_bootstrap.py")
	if err := writeFile(ctx, filepath.Join(a.TreeDir, filepath.FromSlash(output)), []byte(pythonBootstrap(entry)), true); err != nil {
		return "", "", err
	}
	return output, "", nil
}

// pythonBootstrap starts entry as Python would start it: the modules beside it
// are found first.
func pythonBootstrap(entry string) string {
	first := "[os.path.join(root,'_vendor'),root]"
	if folder := path.Dir(entry); folder != "." {
		first = "[os.path.join(root," + strconv.Quote(folder) + "),os.path.join(root,'_vendor'),root]"
	}
	return "import os,runpy,sys\nroot=os.path.dirname(os.path.abspath(__file__))\nsys.path[:0]=" + first + "\nos.chdir(root)\nrunpy.run_path(os.path.join(root," + strconv.Quote(entry) + "),run_name='__main__')\n"
}

func compilePlannedPHP(ctx context.Context, a Artifact, e PlanExecution, entry, relative string, run nativeCommand) (string, string, error) {
	for _, file := range a.Files {
		if !interpretedRuntimeSource(file.Path) || strings.ToLower(path.Ext(file.Path)) != ".php" {
			continue
		}
		detail, err := run(e.Environment.Executable, "-n", "-l", filepath.Join(a.TreeDir, filepath.FromSlash(path.Join(relative, file.Path))))
		if err != nil {
			return "", detail, err
		}
	}
	output := path.Join(relative, "_mdx_router.php")
	quoted := "'" + strings.ReplaceAll(strings.ReplaceAll(entry, "\\", "\\\\"), "'", "\\'") + "'"
	bootstrap := "<?php\nchdir(__DIR__);\nreturn require __DIR__ . '/' . " + quoted + ";\n"
	if err := writeFile(ctx, filepath.Join(a.TreeDir, filepath.FromSlash(output)), []byte(bootstrap), true); err != nil {
		return "", "", err
	}
	return output, "", nil
}
