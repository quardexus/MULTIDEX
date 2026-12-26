// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type nativePlannedRunner func(context.Context, Artifact, PlanExecution, string, ...string) (string, error)
type nativeOutputReader func(context.Context, Artifact, string, string) (map[string]bool, map[string][]string, error)

func compileNativePlanned(ctx context.Context, _ *Workspace, a *Artifact, execution PlanExecution) (plannedOutputs, []Diagnostic, error) {
	return compileNativePlannedWith(ctx, a, execution, runPlannedCommand, plannedOutputFiles)
}

func compileNativePlannedWith(ctx context.Context, a *Artifact, execution PlanExecution, run nativePlannedRunner, outputs nativeOutputReader) (result plannedOutputs, diagnostics []Diagnostic, resultErr error) {
	result = plannedOutputs{RuntimeFiles: map[string]bool{}, NativeFiles: map[string][]string{}}
	fail := func(code, message string) (plannedOutputs, []Diagnostic, error) {
		return plannedOutputs{}, []Diagnostic{{Code: code, Message: message}}, nil
	}
	if err := ctx.Err(); err != nil {
		return plannedOutputs{}, nil, err
	}
	if a == nil || !filepath.IsAbs(a.TreeDir) || !filepath.IsAbs(execution.Environment.Executable) || len(execution.Spec.Targets) == 0 {
		return fail("invalid_build_plan", "Native compilation requires a host-owned source tree, pinned SDK and exact targets.")
	}
	if execution.Environment.RuntimeOnly {
		return fail("sdk_required", "The selected environment can run applications but does not contain the required compiler SDK.")
	}
	seenTargets := map[string]bool{}
	for _, target := range execution.Spec.Targets {
		switch target {
		case "windows-amd64", "windows-arm64", "linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64":
		default:
			return fail("invalid_build_plan", "Native targets must name an exact supported OS and architecture.")
		}
		if seenTargets[target] {
			return fail("invalid_build_plan", "A native target may occur only once in a build plan.")
		}
		seenTargets[target] = true
		if target != execution.Environment.Target {
			return fail("target_unavailable", "This native profile requires an environment on "+target+"; cross-compilation needs a separately verified profile.")
		}
	}
	provider := execution.Spec.ProviderID
	if provider != "multidex.dotnet" && provider != "multidex.jvm" && provider != "multidex.rust" && provider != "multidex.cpp" {
		return fail("unsupported_profile", "No native compiler adapter is registered for "+provider)
	}
	if execution.Spec.ProfileID != provider+"/http" && !(provider == "multidex.dotnet" && execution.Spec.ProfileID == "multidex.dotnet/framework-dependent-http") && !(provider == "multidex.jvm" && jvmProjectProfile(execution.Spec.ProfileID)) {
		return fail("unsupported_profile", "Use a registered build adapter for this profile.")
	}
	entry, problem := nativePlannedPreflight(*a, execution)
	if problem != nil {
		return plannedOutputs{}, []Diagnostic{*problem}, nil
	}
	if provider == "multidex.jvm" && jvmProjectProfile(execution.Spec.ProfileID) {
		if err := jvmProjectPreflight(ctx, *a, execution); err != nil {
			return fail("dependency_preparation_required", err.Error()+" Stage this source draft and call apps.dependencies with exact base_ref, plan_ref and plan_revision; build the returned draft_ref. Captured locks are never regenerated implicitly.")
		}
	}
	for _, target := range execution.Spec.Targets {
		relative := plannedBuildPrefix + target
		publish := filepath.Join(a.TreeDir, filepath.FromSlash(relative+"/publish"))
		if err := os.MkdirAll(publish, 0700); err != nil {
			return plannedOutputs{}, nil, err
		}
		work, err := plannedWork(*a, execution, target)
		if err != nil {
			return plannedOutputs{}, nil, err
		}
		defer discardScratch(work)
		command := func(program string, args ...string) (string, error) { return run(ctx, *a, execution, program, args...) }
		var launch plannedLaunch
		var detail string
		switch provider {
		case "multidex.dotnet":
			launch, detail, err = compilePlannedDotnet(*a, execution, entry, target, work, publish, command)
		case "multidex.jvm":
			if jvmProjectProfile(execution.Spec.ProfileID) {
				launch, detail, err = compilePlannedJVMProject(ctx, *a, execution, target, work, publish, run)
			} else {
				launch, detail, err = compilePlannedJVM(*a, execution, entry, target, work, publish, command)
			}
		case "multidex.rust":
			launch, detail, err = compilePlannedRust(*a, execution, entry, target, work, publish, command)
		case "multidex.cpp":
			launch, detail, err = compilePlannedCPP(*a, execution, entry, target, work, publish, command)
		}
		if err != nil {
			diagnostics, fatal := plannedCompilerFailure(ctx, err, detail)
			return plannedOutputs{}, diagnostics, fatal
		}
		files, native, err := outputs(ctx, *a, relative+"/publish", target)
		if err != nil {
			if ctx.Err() != nil {
				return plannedOutputs{}, nil, ctx.Err()
			}
			return fail("invalid_build_output", err.Error())
		}
		if !files[launch.Executable] && !files[launch.Entrypoint] {
			return fail("missing_build_output", "Compiler did not produce the selected launch artifact.")
		}
		for name := range files {
			result.RuntimeFiles[name] = true
		}
		for name, targets := range native {
			result.NativeFiles[name] = targets
		}
		if launch.Executable != "" {
			result.NativeFiles[launch.Executable] = []string{target}
		}
		result.Launches = append(result.Launches, launch)
	}
	return result, nil, nil
}

func nativePlannedPreflight(a Artifact, execution PlanExecution) (string, *Diagnostic) {
	fail := func(code, message string) (string, *Diagnostic) { return "", &Diagnostic{Code: code, Message: message} }
	entry := execution.Spec.Entrypoint
	if entry == "" {
		entry = "."
	}
	if entry != "." {
		if err := validPath(entry); err != nil {
			return fail("invalid_entrypoint", err.Error())
		}
	}
	has := func(name string) bool { _, ok := fileByPath(a, name); return ok }
	tool := func(name string) bool {
		value, ok := execution.Environment.Tools[name]
		return ok && filepath.IsAbs(value.Path) && value.SHA256 != ""
	}
	switch execution.Spec.ProviderID {
	case "multidex.dotnet":
		major, _ := strconv.Atoi(strings.Split(execution.Environment.Version, ".")[0])
		if major < 8 {
			return fail("native_sdk_required", "The .NET HTTP profile requires SDK 8 or later so all build artifacts stay in the owned output directory.")
		}
		if !strings.HasSuffix(strings.ToLower(entry), ".csproj") {
			candidates := []string{}
			for _, file := range a.Files {
				if path.Dir(file.Path) == entry && strings.HasSuffix(strings.ToLower(file.Path), ".csproj") {
					candidates = append(candidates, file.Path)
				}
			}
			if len(candidates) != 1 {
				return fail("ambiguous_build_source", "Select one .csproj as the plan entrypoint; the chosen directory must contain exactly one project.")
			}
			entry = candidates[0]
		}
		if !has(entry) {
			return fail("missing_build_source", "The selected .csproj is not in the captured source.")
		}
		if !hasDotnetLock(a, path.Dir(entry)) {
			return fail("dependency_lock_required", "Include packages.lock.json (or packages.<rid>.lock.json) generated for this .NET project and RID; restore runs only in locked mode.")
		}
	case "multidex.jvm":
		major, _ := strconv.Atoi(strings.Split(execution.Environment.Version, ".")[0])
		if major < 9 {
			return fail("native_sdk_required", "This JDK profile requires Java 9 or later for the structured jar command; attach a current complete JDK.")
		}
		if !tool("java") || !tool("jar") {
			return fail("native_sdk_required", "Attach the complete JDK with pinned java, javac and jar executables.")
		}
		if jvmProjectProfile(execution.Spec.ProfileID) {
			if execution.Spec.ProfileID == "multidex.jvm/gradle-http" && major < 17 {
				return fail("native_sdk_required", "Gradle 9 requires a pinned JDK17 or later.")
			}
			return ".", nil
		}
		for _, file := range a.Files {
			base := path.Base(file.Path)
			if strings.HasSuffix(file.Path, ".kt") || strings.HasSuffix(file.Path, ".kts") || base == "pom.xml" || base == "build.gradle" || base == "gradlew" {
				return fail("unsupported_profile", "This profile compiles plain Java with the JDK. Kotlin, Maven and Gradle require a separate registered profile and its pinned build tools.")
			}
		}
		if entry == "." {
			entry = "Main.java"
		}
		if !strings.HasSuffix(entry, ".java") || !has(entry) {
			return fail("missing_build_source", "Select the Java source containing main as entrypoint (Main.java by default).")
		}
	case "multidex.rust":
		if !tool("cargo") {
			return fail("native_sdk_required", "Attach the complete Rust SDK with its pinned cargo companion.")
		}
		if path.Base(entry) != "Cargo.toml" {
			entry = path.Join(entry, "Cargo.toml")
		}
		if !has(entry) {
			return fail("missing_build_source", "Include Cargo.toml in the selected Rust project.")
		}
		if !has(path.Join(path.Dir(entry), "Cargo.lock")) {
			return fail("dependency_lock_required", "Include Cargo.lock; the Rust profile builds with --locked and never resolves a new lock implicitly.")
		}
	case "multidex.cpp":
		if !tool("cmake") || !tool("ninja") && !tool("make") {
			return fail("native_sdk_required", "Attach CMake and a pinned Ninja or Make build driver alongside the C/C++ compiler.")
		}
		if path.Base(entry) == "CMakeLists.txt" {
			entry = path.Dir(entry)
		}
		if !has(path.Join(entry, "CMakeLists.txt")) {
			return fail("missing_build_source", "Include CMakeLists.txt with install(TARGETS ... RUNTIME DESTINATION .) for one application executable.")
		}
		for _, file := range a.Files {
			if strings.HasSuffix(file.Path, ".c") && !tool("cc") {
				return fail("native_sdk_required", "C sources require a pinned C compiler companion (cc); a C++ compiler alone is insufficient.")
			}
		}
	}
	return entry, nil
}

type nativeCommand func(string, ...string) (string, error)

func compilePlannedDotnet(a Artifact, e PlanExecution, project, target, work, publish string, run nativeCommand) (plannedLaunch, string, error) {
	launch := plannedLaunch{Target: target, CWD: plannedBuildPrefix + target + "/publish"}
	sdk := e.Environment.Executable
	version, err := run(sdk, "--version")
	if err != nil {
		return launch, version, err
	}
	if strings.TrimSpace(version) != e.Environment.Version {
		return launch, "", fmt.Errorf("project global.json selected a different .NET SDK; pin %s or select that SDK explicitly", e.Environment.Version)
	}
	rids := map[string]string{"windows-amd64": "win-x64", "windows-arm64": "win-arm64", "linux-amd64": "linux-x64", "linux-arm64": "linux-arm64", "darwin-amd64": "osx-x64", "darwin-arm64": "osx-arm64"}
	rid := rids[target]
	if rid == "" {
		return launch, "", fmt.Errorf("unsupported .NET target %s", target)
	}
	ridLock, hasRIDLock := dotnetLockFile(a, project, rid)
	project = filepath.Join(a.TreeDir, filepath.FromSlash(project))
	frameworkDependent := e.Spec.ProfileID == "multidex.dotnet/framework-dependent-http"
	selfContained, appHost := "true", "true"
	if frameworkDependent {
		selfContained, appHost = "false", "false"
	}
	common := []string{"--runtime", rid, "--artifacts-path", work, "--disable-build-servers", "-p:SelfContained=" + selfContained, "-p:PublishSingleFile=false", "-p:PublishAot=false", "-p:UseAppHost=" + appHost, "-p:DebugType=none", "-p:PathMap=" + dotnetPathMap(a.TreeDir, "/app", work, "/build")}
	if hasRIDLock {
		common = append(common, "-p:NuGetLockFilePath="+ridLock)
	}
	detail, err := run(sdk, append([]string{"restore", project, "--locked-mode"}, common...)...)
	if err != nil {
		return launch, detail, err
	}
	args := append([]string{"publish", project, "--no-restore", "--self-contained", selfContained, "--configuration", "Release", "--output", publish}, common...)
	detail, err = run(sdk, args...)
	if err != nil {
		return launch, detail, err
	}
	entries, err := os.ReadDir(publish)
	if err != nil {
		return launch, "", err
	}
	candidates := []string{}
	for _, file := range entries {
		if !strings.HasSuffix(file.Name(), ".runtimeconfig.json") {
			continue
		}
		base := strings.TrimSuffix(file.Name(), ".runtimeconfig.json")
		executable := base
		if frameworkDependent {
			executable += ".dll"
		} else if strings.HasPrefix(target, "windows-") {
			executable += ".exe"
		}
		if nativeRegularFile(filepath.Join(publish, base+".deps.json")) && nativeRegularFile(filepath.Join(publish, executable)) {
			candidates = append(candidates, executable)
		}
	}
	if len(candidates) != 1 {
		return launch, "", fmt.Errorf("publish must produce one apphost with matching .deps.json and .runtimeconfig.json; found %d", len(candidates))
	}
	if frameworkDependent {
		launch.Runtime = "dotnet"
		launch.Entrypoint = plannedBuildPrefix + target + "/publish/" + candidates[0]
		launch.Requirements, err = plannedDotnetRuntimeRequirements(filepath.Join(publish, strings.TrimSuffix(candidates[0], ".dll")+".runtimeconfig.json"), e.Environment)
		if err != nil {
			return launch, "", err
		}
	} else {
		launch.Executable = plannedBuildPrefix + target + "/publish/" + candidates[0]
	}
	return launch, "", nil
}

// hasDotnetLock accepts a shared or RID-specific NuGet lock file beside the project.
func hasDotnetLock(a Artifact, dir string) bool {
	if _, ok := fileByPath(a, path.Join(dir, "packages.lock.json")); ok {
		return true
	}
	for _, f := range a.Files {
		if path.Dir(f.Path) == dir && strings.HasPrefix(path.Base(f.Path), "packages.") && strings.HasSuffix(path.Base(f.Path), ".lock.json") {
			return true
		}
	}
	return false
}

// dotnetLockFile selects packages.<rid>.lock.json when present beside the project.
func dotnetLockFile(a Artifact, project, rid string) (string, bool) {
	name := "packages." + rid + ".lock.json"
	if _, ok := fileByPath(a, path.Join(path.Dir(project), name)); ok {
		return name, true
	}
	return "", false
}

// dotnetPathMap replaces folders of this computer in the symbols of a program.
func dotnetPathMap(pairs ...string) string {
	compiler := strings.NewReplacer("=", "==", ",", ",,")
	var entries []string
	for i := 0; i+1 < len(pairs); i += 2 {
		entries = append(entries, compiler.Replace(pairs[i])+"="+pairs[i+1])
	}
	return strings.NewReplacer("%", "%25", ",", "%2C", ";", "%3B").Replace(strings.Join(entries, ","))
}

var javaPackage = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)*)\s*;`)
var javaTrivia = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\r\n]*|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'`)
var javaClass = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

func compilePlannedJVM(a Artifact, e PlanExecution, entry, target, work, publish string, run nativeCommand) (plannedLaunch, string, error) {
	launch := plannedLaunch{Target: target, Runtime: "multidex.jvm", Entrypoint: plannedBuildPrefix + target + "/publish/app.jar", RuntimeArgs: []string{"-jar"}}
	file, ok := fileByPath(a, entry)
	if !ok || file.Bytes > 1<<20 {
		return launch, "", fmt.Errorf("Java entry source is absent or exceeds the bounded parser size")
	}
	source, err := os.ReadFile(filepath.Join(a.TreeDir, filepath.FromSlash(entry)))
	if err != nil {
		return launch, "", err
	}
	main := strings.TrimSuffix(path.Base(entry), ".java")
	if !javaClass.MatchString(main) {
		return launch, "", fmt.Errorf("use an ordinary Java main-class filename in this JDK profile")
	}
	if match := javaPackage.FindSubmatch(javaTrivia.ReplaceAll(source, []byte(" "))); len(match) > 1 {
		main = string(match[1]) + "." + main
	}
	classes := filepath.Join(work, "classes")
	if err = os.MkdirAll(classes, 0700); err != nil {
		return launch, "", err
	}
	// Before Java 18 the argfile is read in the code page of Windows otherwise.
	args := []string{"-J-Dfile.encoding=UTF-8", "-encoding", "UTF-8", "-proc:none", "-d", classes}
	sources := []string{}
	for _, file := range a.Files {
		if strings.HasSuffix(file.Path, ".java") && !strings.HasPrefix(file.Path, plannedBuildPrefix) {
			sources = append(sources, file.Path)
		}
	}
	sort.Strings(sources)
	if len(sources) == 0 {
		return launch, "", fmt.Errorf("no Java sources in captured project")
	}
	// A javac argfile avoids Windows' command-line limit. javac runs in the
	// project folder and parses the quotes itself, no command shell does.
	var argfile strings.Builder
	for _, source := range sources {
		argfile.WriteString(strconv.Quote(source))
		argfile.WriteByte('\n')
	}
	argumentPath := filepath.Join(work, "sources.args")
	if err = os.WriteFile(argumentPath, []byte(argfile.String()), 0600); err != nil {
		return launch, "", err
	}
	args = append(args, "@"+argumentPath)
	detail, err := run(e.Environment.Executable, args...)
	if err != nil {
		return launch, detail, err
	}
	detail, err = run(e.Environment.Tools["jar"].Path, "--create", "--file", filepath.Join(publish, "app.jar"), "--main-class", main, "-C", classes, ".")
	if err == nil && !nativeRegularFile(filepath.Join(publish, "app.jar")) {
		return launch, detail, fmt.Errorf("jar did not produce a nonempty regular application archive")
	}
	return launch, detail, err
}

func compilePlannedRust(a Artifact, e PlanExecution, manifest, target, work, publish string, run nativeCommand) (plannedLaunch, string, error) {
	launch := plannedLaunch{Target: target}
	version, err := run(e.Environment.Executable, "-vV")
	if err != nil {
		return launch, version, err
	}
	triple := ""
	for _, line := range strings.Split(version, "\n") {
		if strings.HasPrefix(line, "host: ") {
			triple = strings.TrimSpace(strings.TrimPrefix(line, "host: "))
		}
	}
	if rustTripleTarget(triple) != target {
		return launch, "", fmt.Errorf("pinned Rust host triple does not match the selected exact target")
	}
	cargo := e.Environment.Tools["cargo"].Path
	manifestPath := filepath.Join(a.TreeDir, filepath.FromSlash(manifest))
	metadata, err := run(cargo, "metadata", "--format-version", "1", "--no-deps", "--locked", "--manifest-path", manifestPath)
	if err != nil {
		return launch, metadata, err
	}
	var model struct {
		Packages []struct {
			ManifestPath string `json:"manifest_path"`
			DefaultRun   string `json:"default_run"`
			Targets      []struct {
				Name string   `json:"name"`
				Kind []string `json:"kind"`
			} `json:"targets"`
		} `json:"packages"`
	}
	if err = json.Unmarshal([]byte(metadata), &model); err != nil {
		return launch, "", fmt.Errorf("cargo returned invalid or truncated project metadata: %w", err)
	}
	candidates := []string{}
	for _, pkg := range model.Packages {
		if filepath.Clean(pkg.ManifestPath) != filepath.Clean(manifestPath) {
			continue
		}
		for _, candidate := range pkg.Targets {
			if containsNativeString(candidate.Kind, "bin") && (pkg.DefaultRun == "" || pkg.DefaultRun == candidate.Name) {
				candidates = append(candidates, candidate.Name)
			}
		}
	}
	if len(candidates) != 1 || !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(candidates[0]) {
		return launch, "", fmt.Errorf("select one Rust application binary with package.default-run; ambiguous executable targets cannot be guessed")
	}
	name := candidates[0]
	detail, err := run(cargo, "build", "--locked", "--release", "--manifest-path", manifestPath, "--target", triple, "--target-dir", work, "--bin", name)
	if err != nil {
		return launch, detail, err
	}
	if strings.HasPrefix(target, "windows-") {
		name += ".exe"
	}
	if err = copyNativeGenerated(work, filepath.Join(work, triple, "release", name), filepath.Join(publish, name)); err != nil {
		return launch, "", err
	}
	// Cargo's profile builds an executable and statically links Rust crates.
	// Native shared dependencies must be supplied by an explicit custom profile.
	launch.Executable = plannedBuildPrefix + target + "/publish/" + name
	return launch, "", nil
}

func rustTripleTarget(triple string) string {
	arch := ""
	if strings.HasPrefix(triple, "x86_64-") {
		arch = "amd64"
	} else if strings.HasPrefix(triple, "aarch64-") {
		arch = "arm64"
	} else {
		return ""
	}
	for _, pair := range [][2]string{{"-pc-windows-msvc", "windows"}, {"-pc-windows-gnu", "windows"}, {"-unknown-linux-gnu", "linux"}, {"-unknown-linux-musl", "linux"}, {"-apple-darwin", "darwin"}} {
		if strings.HasSuffix(triple, pair[0]) {
			return pair[1] + "-" + arch
		}
	}
	return ""
}

func compilePlannedCPP(a Artifact, e PlanExecution, entry, target, work, publish string, run nativeCommand) (plannedLaunch, string, error) {
	launch := plannedLaunch{Target: target, CWD: plannedBuildPrefix + target + "/publish"}
	cmake := e.Environment.Tools["cmake"].Path
	driver, generator := e.Environment.Tools["ninja"].Path, "Ninja"
	if driver == "" {
		driver = e.Environment.Tools["make"].Path
		generator = "Unix Makefiles"
		if strings.HasPrefix(target, "windows-") {
			generator = "MinGW Makefiles"
		}
	}
	args := []string{"-S", filepath.Join(a.TreeDir, filepath.FromSlash(entry)), "-B", work, "-G", generator, "-DCMAKE_BUILD_TYPE=Release", "-DCMAKE_CXX_COMPILER=" + e.Environment.Executable, "-DCMAKE_MAKE_PROGRAM=" + driver, "-DCMAKE_INSTALL_PREFIX=" + publish}
	if cc := e.Environment.Tools["cc"].Path; cc != "" {
		args = append(args, "-DCMAKE_C_COMPILER="+cc)
	}
	// Strip host build directory from __FILE__ and debug symbols on GCC/Clang.
	isMSVC := (e.Environment.NativeSDK != nil && e.Environment.NativeSDK.Kind == "windows-msvc") || strings.HasPrefix(strings.ToLower(filepath.Base(e.Environment.Executable)), "cl")
	if !isMSVC && !strings.ContainsAny(a.TreeDir, " \t") {
		remap := "-ffile-prefix-map=" + a.TreeDir + "=/app"
		args = append(args, "-DCMAKE_C_FLAGS="+remap, "-DCMAKE_CXX_FLAGS="+remap)
	}
	detail, err := run(cmake, args...)
	if err != nil {
		return launch, detail, err
	}
	detail, err = run(cmake, "--build", work, "--config", "Release", "--parallel", "2")
	if err != nil {
		return launch, detail, err
	}
	detail, err = run(cmake, "--install", work, "--config", "Release", "--prefix", publish)
	if err != nil {
		return launch, detail, err
	}
	candidates := []string{}
	err = filepath.WalkDir(publish, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("CMake install produced a link or non-regular file")
		}
		base := strings.ToLower(entry.Name())
		if strings.HasSuffix(base, ".dll") || strings.HasSuffix(base, ".so") || strings.Contains(base, ".so.") || strings.HasSuffix(base, ".dylib") || strings.HasSuffix(base, ".a") || strings.HasSuffix(base, ".lib") {
			return nil
		}
		candidate := strings.HasPrefix(target, "windows-") && strings.HasSuffix(base, ".exe") || !strings.HasPrefix(target, "windows-") && info.Mode().Perm()&0111 != 0
		if candidate {
			if info.Size() == 0 {
				return fmt.Errorf("CMake install produced an empty application executable")
			}
			relative, err := filepath.Rel(publish, name)
			if err != nil {
				return err
			}
			candidates = append(candidates, filepath.ToSlash(relative))
		}
		return nil
	})
	if err != nil {
		return launch, "", err
	}
	if len(candidates) != 1 {
		return launch, "", fmt.Errorf("CMake install must publish exactly one runnable application (found %d); add install(TARGETS ... RUNTIME DESTINATION .) and use a separate profile for multiple executables", len(candidates))
	}
	launch.Executable = plannedBuildPrefix + target + "/publish/" + candidates[0]
	return launch, "", nil
}

func nativeRegularFile(name string) bool {
	info, err := os.Lstat(name)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}
func containsNativeString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func copyNativeGenerated(root, from, to string) error {
	if err := realDirectory(root); err != nil {
		return fmt.Errorf("generated binary root is not an owned directory: %w", err)
	}
	relative, err := filepath.Rel(root, from)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) || filepath.IsAbs(relative) {
		return fmt.Errorf("generated binary escapes the owned build directory")
	}
	current := root
	for _, part := range strings.Split(relative, string(os.PathSeparator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("generated binary path contains a link")
		}
	}
	if !nativeRegularFile(from) {
		return fmt.Errorf("compiler returned no regular application executable")
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// CLR IL and ReadyToRun assemblies are managed runtime artifacts. R2R uses a
// PE envelope even on Linux/macOS, so PE machine alone cannot classify its OS.
// Mixed-mode PE without an ILONLY flag or a real RTR header remains native.
// https://github.com/dotnet/runtime/blob/main/docs/design/coreclr/botr/readytorun-format.md
func plannedManagedAssembly(name string) bool {
	file, err := os.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	// debug/pe rejects the OS-XOR machine IDs used by Linux/macOS R2R.
	// Read only bounded PE/CLR headers instead of loading symbol tables or
	// pretending the envelope's Machine field is a Windows compatibility claim.
	read := func(offset int64, size int) []byte {
		data := make([]byte, size)
		if _, err := file.ReadAt(data, offset); err != nil {
			return nil
		}
		return data
	}
	dos := read(0, 64)
	if len(dos) != 64 || string(dos[:2]) != "MZ" {
		return false
	}
	peOffset := int64(binary.LittleEndian.Uint32(dos[60:64]))
	if peOffset < 64 || peOffset > 1<<20 {
		return false
	}
	coff := read(peOffset, 24)
	if len(coff) != 24 || string(coff[:4]) != "PE\x00\x00" {
		return false
	}
	sectionCount := int(binary.LittleEndian.Uint16(coff[6:8]))
	optionalSize := int(binary.LittleEndian.Uint16(coff[20:22]))
	if sectionCount < 1 || sectionCount > 128 || optionalSize < 96 || optionalSize > 4096 {
		return false
	}
	optional := read(peOffset+24, optionalSize)
	if len(optional) != optionalSize {
		return false
	}
	directoryOffset := 96
	switch binary.LittleEndian.Uint16(optional[:2]) {
	case 0x10b:
	case 0x20b:
		directoryOffset = 112
	default:
		return false
	}
	if optionalSize < directoryOffset+15*8 || binary.LittleEndian.Uint32(optional[directoryOffset-4:directoryOffset]) < 15 {
		return false
	}
	clrRVA := binary.LittleEndian.Uint32(optional[directoryOffset+14*8:])
	clrSize := binary.LittleEndian.Uint32(optional[directoryOffset+14*8+4:])
	if clrRVA == 0 || clrSize < 72 {
		return false
	}
	sections := read(peOffset+24+int64(optionalSize), sectionCount*40)
	if len(sections) != sectionCount*40 {
		return false
	}
	readRVA := func(rva uint32, size int) []byte {
		for i := 0; i < sectionCount; i++ {
			section := sections[i*40 : (i+1)*40]
			address := binary.LittleEndian.Uint32(section[12:16])
			sectionSize := binary.LittleEndian.Uint32(section[16:20])
			offset := binary.LittleEndian.Uint32(section[20:24])
			if rva < address {
				continue
			}
			delta := uint64(rva) - uint64(address)
			if delta+uint64(size) > uint64(sectionSize) {
				continue
			}
			return read(int64(uint64(offset)+delta), size)
		}
		return nil
	}
	header := readRVA(clrRVA, 72)
	if len(header) != 72 || binary.LittleEndian.Uint32(header[:4]) < 72 {
		return false
	}
	if binary.LittleEndian.Uint32(header[16:20])&1 != 0 {
		return true
	}
	rtrRVA, rtrSize := binary.LittleEndian.Uint32(header[64:68]), binary.LittleEndian.Uint32(header[68:72])
	if rtrRVA == 0 || rtrSize < 16 {
		return false
	}
	rtr := readRVA(rtrRVA, 16)
	return len(rtr) == 16 && binary.LittleEndian.Uint32(rtr[:4]) == 0x00525452 && binary.LittleEndian.Uint16(rtr[4:6]) > 0
}
