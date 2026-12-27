// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/processguard"
)

const goBuildTimeout = 15 * time.Minute

type goBuildTarget struct{ platform, arch, output, entry string }

// compileGo restores the managed Go recipe. Its entrypoint comes from the old
// Go executable, falling back to the root main package for legacy packages.
// Package scripts, go generate, tests and the resulting app never execute
// during building. Every advertised target must compile successfully.
func (w *Workspace) compileGo(ctx context.Context, a *Artifact) (diagnostics []Diagnostic, resultErr error) {
	return w.compileGoResolved(ctx, a, "")
}

func (w *Workspace) compileGoResolved(ctx context.Context, a *Artifact, resolvedGo string, resolvedEnvironment ...[]string) (diagnostics []Diagnostic, resultErr error) {
	failure := func(code, message string) ([]Diagnostic, error) {
		return []Diagnostic{{Code: code, Message: message}}, nil
	}
	if _, ok := fileByPath(*a, "go.mod"); !ok {
		return failure("missing_build_source", "The native package does not include go.mod. Rebuilding requires the complete Go module source in the package; build scripts are not executed.")
	}
	goPath := resolvedGo
	var err error
	if goPath == "" {
		goPath, err = exec.LookPath("go")
		if err != nil {
			return failure("toolchain_unavailable", "Rebuilding this native package requires the Go toolchain on the host PATH.")
		}
	}
	buildDir, finish, err := prepareGoBuildDirectory(ctx, *a)
	if err != nil {
		return failure("toolchain_unavailable", "Prepare Go working directory: "+err.Error())
	}
	defer func() { resultErr = errors.Join(resultErr, finish()) }()
	buildContext, cancel := context.WithTimeout(ctx, goBuildTimeout)
	defer cancel()
	baseEnvironment := os.Environ()
	if len(resolvedEnvironment) > 0 {
		baseEnvironment = resolvedEnvironment[0]
	}
	env, err := portableGoBuildEnvironment(baseEnvironment, w.goRuntimeRoot, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return failure("toolchain_unavailable", "Prepare portable Go build environment: "+err.Error())
	}
	// Read the module's structured declaration with the toolchain's own parser.
	// A local replacement is usable only when its sources are in this signed
	// package; ambient workspaces, overlays and external source trees are absent.
	moduleJSON, detail, err := runGoCompiler(buildContext, goPath, buildDir, env, 1<<20, "mod", "edit", "-json")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return failure("compile_failed", "Read go.mod: "+compilerFailure(stoppedByLimit(ctx, err, goBuildTimeout), detail))
	}
	var module struct {
		Module  struct{ Path string }
		Replace []struct {
			New struct{ Path, Version string }
		}
	}
	if err = json.Unmarshal(moduleJSON, &module); err != nil {
		return failure("compile_failed", "Go returned an invalid or oversized module declaration: "+err.Error())
	}
	for _, replace := range module.Replace {
		if replace.New.Version != "" {
			continue
		}
		local := filepath.ToSlash(filepath.Clean(replace.New.Path))
		if filepath.IsAbs(replace.New.Path) || local == ".." || strings.HasPrefix(local, "../") || strings.Contains(local, ":") {
			return failure("external_build_source", "go.mod replacement escapes the package: "+replace.New.Path+". Include dependency sources inside the package or use a versioned module dependency.")
		}
	}
	targets := make([]goBuildTarget, 0, len(a.Manifest.Executable))
	for platform, output := range a.Manifest.Executable {
		target := goBuildTarget{platform: platform, arch: runtime.GOARCH, output: output, entry: "."}
		var info *debug.BuildInfo
		if recipe := a.Manifest.Runtime.GoBuild; recipe != nil {
			target.entry = recipe.Entrypoint
			if target.entry != "." {
				target.entry = "./" + target.entry
			}
			for _, pair := range recipe.Targets {
				os, arch, _ := strings.Cut(pair, "-")
				if os == platform {
					target.arch = arch
				}
			}
		} else {
			info, err = w.previousGoBuildInfo(ctx, *a, output)
			if err != nil {
				return nil, err
			}
		}
		if info != nil {
			// The manifest only records GOOS. Preserve the existing GOARCH and
			// entrypoint, including when a failed attempt removed its outputs.
			for _, setting := range info.Settings {
				if setting.Key == "GOARCH" {
					target.arch = setting.Value
				}
			}
			modulePath := info.Main.Path
			if modulePath == "" {
				modulePath = module.Module.Path
			}
			if info.Path != "" && info.Path != "command-line-arguments" && info.Path != modulePath {
				rel, ok := strings.CutPrefix(info.Path, modulePath+"/")
				if !ok || modulePath == "" || validPath(rel) != nil {
					return failure("missing_build_source", "The previous Go entrypoint is not inside this module: "+info.Path)
				}
				target.entry = "./" + rel
			}
		}
		if !goMainPackage(*a, target.entry) {
			return failure("missing_build_source", "The managed Go entrypoint "+target.entry+" has no main package sources in this package.")
		}
		targets = append(targets, target)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].platform < targets[j].platform })
	// No failed attempt may leave inherited executables looking current. A
	// repair starts with the authored source and rebuilds this entire target set.
	for _, target := range targets {
		output := filepath.Join(buildDir, filepath.FromSlash(target.output))
		if err := os.Remove(output); err != nil && !errors.Is(err, os.ErrNotExist) {
			return failure("compile_failed", "Remove previous compiler output: "+err.Error())
		}
	}
	for _, target := range targets {
		output := filepath.Join(buildDir, filepath.FromSlash(target.output))
		if err := os.MkdirAll(filepath.Dir(output), 0700); err != nil {
			return failure("compile_failed", "Prepare compiler output: "+err.Error())
		}
		env, err = portableGoBuildEnvironment(baseEnvironment, w.goRuntimeRoot, target.platform, target.arch)
		if err != nil {
			return failure("toolchain_unavailable", err.Error())
		}
		_, detail, err = runGoCompiler(buildContext, goPath, buildDir, env, 8<<10,
			"build", "-buildvcs=false", "-trimpath", "-mod=mod", "-buildmode=exe", "-ldflags", "-s -w", "-o", output, target.entry)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return failure("compile_failed", fmt.Sprintf("Go build for %s/%s failed: %s", target.platform, target.arch, compilerFailure(stoppedByLimit(ctx, err, goBuildTimeout), detail)))
		}
		info, err := os.Lstat(output)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return failure("compile_failed", "Go build returned no regular executable: "+target.output)
		}
	}
	// Platforms must describe the freshly built executable map, including when
	// an older package incorrectly advertised all while shipping one binary.
	a.Manifest.Platforms = make([]string, len(targets))
	for index, target := range targets {
		a.Manifest.Platforms[index] = target.platform
	}
	// Planned builds compose several exact target outputs and write their
	// QBOX2 contract once. Never persist a temporary legacy launch in that tree.
	if resolvedGo != "" {
		return nil, nil
	}
	raw, err := json.MarshalIndent(a.Manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err = writeFile(ctx, filepath.Join(a.TreeDir, "manifest.json"), raw, false); err != nil {
		return nil, err
	}
	return nil, nil
}

func goMainPackage(a Artifact, entry string) bool {
	directory := strings.TrimPrefix(entry, "./")
	for _, file := range a.Files {
		if filepath.ToSlash(filepath.Dir(file.Path)) != directory || !strings.HasSuffix(file.Path, ".go") || strings.HasSuffix(file.Path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), filepath.Join(a.TreeDir, filepath.FromSlash(file.Path)), nil, parser.PackageClauseOnly)
		if err == nil && parsed.Name.Name == "main" {
			return true
		}
	}
	return false
}

// Failed candidates intentionally have no old binary. Follow their immutable
// ancestry to recover compiler metadata without a second mutable build plan.
func (w *Workspace) previousGoBuildInfo(ctx context.Context, a Artifact, output string) (*debug.BuildInfo, error) {
	seen := map[string]bool{}
	binding := a.Binding
	for !seen[a.Ref] {
		seen[a.Ref] = true
		if file, ok := fileByPath(a, output); ok {
			raw, err := verifiedFile(ctx, a, file)
			if err != nil {
				return nil, err
			}
			if info, err := buildinfo.Read(bytes.NewReader(raw)); err == nil {
				return info, nil
			}
		}
		if a.ParentRef == "" {
			return nil, nil
		}
		parent, err := w.Load(ctx, a.Owner, a.ParentRef)
		if err != nil {
			return nil, err
		}
		if parent.Binding != binding {
			return nil, errors.New("compiler source ancestry has a different app binding")
		}
		a = parent
	}
	return nil, errors.New("compiler source ancestry contains a cycle")
}

func compilerFailure(err error, detail string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return err.Error()
	}
	var status *exec.ExitError
	if errors.As(err, &status) { // the exit status adds nothing to the output
		return detail
	}
	return detail + "\n" + err.Error()
}

// stoppedByLimit names the time limit that ended a command. ctx is without it.
func stoppedByLimit(ctx context.Context, err error, limit time.Duration) error {
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("stopped after %.0f minutes, the time limit of a build", limit.Minutes())
	}
	return err
}

func portableGoBuildEnvironment(base []string, root, goos, goarch string) ([]string, error) {
	if !filepath.IsAbs(root) {
		return nil, errors.New("Go build runtime root must be absolute")
	}
	overrides := []string{
		"GOCACHE=" + filepath.Join(root, "build-cache"),
		"GOMODCACHE=" + filepath.Join(root, "module-cache"),
		"GOPATH=" + filepath.Join(root, "gopath"),
		"GOTMPDIR=" + filepath.Join(root, "temp"),
		"TMP=" + filepath.Join(root, "temp"),
		"TEMP=" + filepath.Join(root, "temp"),
		"TMPDIR=" + filepath.Join(root, "temp"),
		"GOENV=off", "GOTELEMETRY=off", "GOTOOLCHAIN=local", "GOWORK=off",
		"GOFLAGS=", "GOCACHEPROG=", "CGO_ENABLED=0", "GOVCS=*:off",
		"GOOS=" + goos, "GOARCH=" + goarch,
	}
	for _, entry := range overrides[:4] {
		_, directory, _ := strings.Cut(entry, "=")
		if err := os.MkdirAll(directory, 0700); err != nil {
			return nil, err
		}
	}
	replaced := map[string]bool{}
	for _, entry := range overrides {
		key, _, _ := strings.Cut(entry, "=")
		replaced[strings.ToUpper(key)] = true
	}
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if !replaced[strings.ToUpper(key)] {
			env = append(env, entry)
		}
	}
	return append(env, overrides...), nil
}

// Compiler output is bounded while pipes keep draining. Diagnostics retain the
// final errors, and the structured go.mod response must fit completely.
type compilerOutput struct {
	mu              sync.Mutex
	data            []byte
	limit           int
	tail, truncated bool
}

func (b *compilerOutput) Write(raw []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	size := len(raw)
	if b.tail {
		b.data = append(b.data, raw...)
		if len(b.data) > b.limit {
			b.data = b.data[len(b.data)-b.limit:]
			b.truncated = true
		}
	} else {
		remaining := b.limit - len(b.data)
		if len(raw) > remaining {
			raw, b.truncated = raw[:remaining], true
		}
		b.data = append(b.data, raw...)
	}
	return size, nil
}

func runGoCompiler(ctx context.Context, program, directory string, env []string, maxOutput int, args ...string) ([]byte, string, error) {
	stdout := &compilerOutput{limit: maxOutput}
	stderr := &compilerOutput{limit: 8 << 10, tail: true}
	cmd := exec.Command(program, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = directory, env, stdout, stderr
	err := processguard.Run(ctx, cmd)
	if stdout.truncated && err == nil {
		err = errors.New("compiler output exceeded its limit")
	}
	return stdout.data, string(stderr.data), err
}
