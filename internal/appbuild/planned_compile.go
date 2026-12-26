// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/quardexus/dexus/consolekit"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const projectRecipePath = ".multidex-project.json"

// This portable description contains no host paths, workspace credentials or
// environment IDs. Imported projects still require a new local plan; this is
// authoring information, never authority to omit sources or execute commands.
func writePlannedProjectRecipe(ctx context.Context, a Artifact, execution PlanExecution) error {
	recipe := struct {
		Schema          string             `json:"schema"`
		ProviderID      string             `json:"provider_id"`
		ProviderVersion string             `json:"provider_version"`
		ProfileID       string             `json:"profile_id"`
		Backend         bool               `json:"backend"`
		Entrypoint      string             `json:"entrypoint"`
		Targets         []string           `json:"targets"`
		SDKVersion      string             `json:"sdk_version,omitempty"`
		Manifest        installer.Manifest `json:"manifest"`
	}{"mdx-project/1", execution.Spec.ProviderID, execution.Spec.ProviderVersion, execution.Spec.ProfileID, execution.Spec.Backend, execution.Spec.Entrypoint, execution.Spec.Targets, execution.Spec.EnvironmentVersion, a.Manifest}
	raw, err := json.MarshalIndent(recipe, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(ctx, filepath.Join(a.TreeDir, projectRecipePath), raw, false)
}

// PlannedDraftManifest is metadata for an editable project, not an installable
// QBOX. The launch and artifact contract is created only from compiler output.
func PlannedDraftManifest(m installer.Manifest, execution PlanExecution) (installer.Manifest, error) {
	spec := execution.Spec
	if spec.Project != m.Name || spec.ID == "" || spec.Revision == 0 || spec.ProviderID != execution.Provider.ID || spec.ProviderVersion != execution.Provider.Version {
		return installer.Manifest{}, fmt.Errorf("build specification does not match the project or pinned provider")
	}
	if spec.Source.Policy != "include" && spec.Source.Policy != "omit" || spec.Source.Policy == "omit" && (spec.Source.ChoiceRef == "" || strings.TrimSpace(spec.Source.Reason) == "") {
		return installer.Manifest{}, fmt.Errorf("source policy requires a host-owned explicit build decision")
	}
	var profile *stackmanager.Profile
	for i := range execution.Provider.Profiles {
		if execution.Provider.Profiles[i].ID == spec.ProfileID {
			profile = &execution.Provider.Profiles[i]
		}
	}
	if profile == nil || profile.Backend != spec.Backend || len(spec.Targets) == 0 {
		return installer.Manifest{}, fmt.Errorf("build profile or targets differ from the selected plan")
	}
	preserved := map[string]bool{}
	for _, target := range spec.PreserveTargets {
		if !stackmanager.ValidTarget(target) || preserved[target] {
			return installer.Manifest{}, fmt.Errorf("invalid or duplicate preserved build target: %s", target)
		}
		preserved[target] = true
	}
	if len(preserved) > 0 && spec.BaseRef == "" {
		return installer.Manifest{}, fmt.Errorf("preserving compiled targets requires base_ref")
	}
	seen := map[string]bool{}
	for _, target := range spec.Targets {
		if !stackmanager.ValidTarget(target) || seen[target] {
			return installer.Manifest{}, fmt.Errorf("invalid or duplicate build target: %s", target)
		}
		seen[target] = true
		if preserved[target] {
			continue
		}
		allowed := false
		for _, capability := range profile.Capabilities {
			allowed = allowed || capability.Target == target && (capability.Build == "native" || capability.Build == "cross")
		}
		if !allowed {
			return installer.Manifest{}, fmt.Errorf("provider cannot build selected target: %s", target)
		}
	}
	for _, target := range spec.PreserveTargets {
		if !seen[target] {
			return installer.Manifest{}, fmt.Errorf("preserved target must remain in selected targets: %s", target)
		}
	}
	buildTargets := stackmanager.BuildTargets(spec)
	if len(preserved) > 0 && len(buildTargets) == 0 {
		return installer.Manifest{}, fmt.Errorf("at least one new target must be built alongside preserved targets")
	}
	if spec.Entrypoint != "." {
		if err := validPath(spec.Entrypoint); err != nil || strings.HasPrefix(spec.Entrypoint, "-") || strings.Contains(spec.Entrypoint, "...") {
			return installer.Manifest{}, fmt.Errorf("build entrypoint must be a project-relative path")
		}
	}
	hasNative := false
	for _, target := range buildTargets {
		if !qdex.ContainerTarget(target) {
			hasNative = true
			continue
		}
		if execution.Docker == nil || execution.Docker.Status != "ready" || execution.Docker.Target() != target {
			return installer.Manifest{}, fmt.Errorf("container build requires the exact resolved Docker environment")
		}
	}
	if spec.ProviderID != "multidex.web" && hasNative {
		e := execution.Environment
		if e.ID == "" || e.ID != spec.EnvironmentID || e.ProviderID != spec.ProviderID || e.Version != spec.EnvironmentVersion || !filepath.IsAbs(e.Executable) || !hashPattern.MatchString(e.SHA256) {
			return installer.Manifest{}, fmt.Errorf("build requires the exact resolved development environment")
		}
	}
	m.FormatVersion, m.Package, m.Compatibility = "1.0", nil, nil
	m.Command, m.Executable, m.Runtime.GoBuild = "", nil, nil
	m.Runtime.Dependencies = nil // legacy shell inference is not a QBOX2 runtime pin
	if !spec.Backend {
		m.Frontend, m.Index, m.Runtime.Mode = true, spec.Entrypoint, "web"
	} else {
		m.Runtime.Mode = "binary"
	}
	if len(spec.Interfaces) > 0 {
		m = withInterfaces(m, spec)
	}
	if err := validateAuthoringManifest(m, true); err != nil {
		return installer.Manifest{}, err
	}
	return installer.NormalizeBuildDraftManifest(m)
}

// withInterfaces declares what the plan chose. A console client the package
// already had keeps its own arguments.
func withInterfaces(m installer.Manifest, spec stackmanager.BuildSpec) installer.Manifest {
	if m.Frontend = spec.HasInterface(stackmanager.InterfaceGUI); !m.Frontend {
		m.Index = ""
	}
	if !spec.HasInterface(stackmanager.InterfaceCLI) {
		m.Console = nil
	} else if m.Console == nil || !m.Console.Interactive() {
		m.Console = &consolekit.Declaration{Schema: consolekit.SchemaVersion, Mode: consolekit.ModeNative, Renderer: consolekit.RendererPseudographic, Args: []string{"--console"}}
	}
	return m
}

func removePlannedOutputs(tree string) error {
	if !filepath.IsAbs(tree) {
		return fmt.Errorf("build output cleanup requires an absolute project root")
	}
	if err := realDirectory(tree); err != nil {
		return err
	}
	root := filepath.Clean(tree)
	output := filepath.Join(root, strings.TrimSuffix(plannedBuildPrefix, "/"))
	if filepath.Dir(output) != root {
		return fmt.Errorf("build output cleanup escaped its project")
	}
	return removeScratch(output)
}

func (w *Workspace) compilePlanned(ctx context.Context, a *Artifact, execution PlanExecution) ([]Diagnostic, error) {
	if len(execution.Spec.PreserveTargets) > 0 {
		diagnostics, err := validatePreservedTargets(ctx, *a, execution)
		if err != nil || len(diagnostics) > 0 {
			return diagnostics, err
		}
	}
	cache, cleanup, cacheErr := preparePlannedCache()
	if cacheErr != nil {
		return nil, cacheErr
	}
	execution.cacheRoot = cache
	execution.containerJournalRoot = filepath.Join(w.root, containerBuildsDirectory)
	execution.downloads = filepath.Join(w.root, downloadsDirectory)
	defer cleanup()
	outputs := plannedOutputs{RuntimeFiles: map[string]bool{}, NativeFiles: map[string][]string{}}
	var diagnostics []Diagnostic
	var err error
	native := execution
	native.Spec.Targets = nil
	container := execution
	container.Spec.Targets = nil
	for _, target := range stackmanager.BuildTargets(execution.Spec) {
		if qdex.ContainerTarget(target) {
			container.Spec.Targets = append(container.Spec.Targets, target)
		} else {
			native.Spec.Targets = append(native.Spec.Targets, target)
		}
	}
	if len(native.Spec.Targets) > 0 {
		outputs, diagnostics, err = w.compilePlannedNativeTargets(ctx, a, native)
	}
	if err == nil && len(diagnostics) == 0 && len(container.Spec.Targets) > 0 {
		var built plannedOutputs
		built, diagnostics, err = compileContainerPlanned(ctx, a, container)
		for name, value := range built.RuntimeFiles {
			outputs.RuntimeFiles[name] = value
		}
		for name, value := range built.NativeFiles {
			outputs.NativeFiles[name] = value
		}
		outputs.Launches = append(outputs.Launches, built.Launches...)
	}
	if err == nil && len(diagnostics) == 0 && len(execution.Spec.PreserveTargets) > 0 {
		diagnostics, err = materializePreservedTargets(ctx, *a, execution, &outputs)
	}
	if err != nil {
		return diagnostics, err
	}
	return w.finishPlannedCompile(ctx, a, execution, outputs, diagnostics)
}

func (w *Workspace) compilePlannedNativeTargets(ctx context.Context, a *Artifact, execution PlanExecution) (outputs plannedOutputs, diagnostics []Diagnostic, err error) {
	switch execution.Spec.ProviderID {
	case "multidex.web":
		outputs = plannedOutputs{RuntimeFiles: map[string]bool{}, NativeFiles: map[string][]string{}}
		for _, file := range a.Files {
			if file.Path != "manifest.json" && file.Path != installer.SignatureName && file.Path != projectRecipePath {
				outputs.RuntimeFiles[file.Path] = true
			}
		}
	case "multidex.go":
		outputs, diagnostics, err = w.compileGoPlanned(ctx, a, execution)
	case "multidex.dotnet", "multidex.jvm", "multidex.rust", "multidex.cpp":
		outputs, diagnostics, err = compileNativePlanned(ctx, w, a, execution)
	default:
		outputs, diagnostics, err = compileInterpretedPlanned(ctx, w, a, execution)
	}
	return
}

func (w *Workspace) finishPlannedCompile(ctx context.Context, a *Artifact, execution PlanExecution, outputs plannedOutputs, diagnostics []Diagnostic) ([]Diagnostic, error) {
	var err error
	// Index the actual authored files after dependency locks have been updated.
	// Compiler scratch must already be removed by its adapter.
	a.Files, err = scanArtifactTree(ctx, *a)
	if err != nil {
		return nil, err
	}
	if len(diagnostics) > 0 {
		// Failed compiler output is never a ready package and does not survive
		// as a stale launch artifact in a repair draft.
		if err = removePlannedOutputs(a.TreeDir); err != nil {
			return nil, err
		}
		a.Files, err = scanArtifactTree(ctx, *a)
		return diagnostics, err
	}
	// Public frontend assets and the authored icon remain usable when the
	// distribution omits backend source. Adapters may add their own generated
	// frontend payload; these roots retain the manifest's exact asset paths.
	provider := strings.TrimPrefix(execution.Spec.ProviderID, "multidex.")
	inProject := slices.ContainsFunc(outputs.Launches, func(launch plannedLaunch) bool { return launch.Container == nil && launch.CWD == "" })
	for _, file := range a.Files {
		if strings.HasPrefix(file.Path, plannedBuildPrefix) || file.Path == projectRecipePath {
			continue
		}
		// A program that runs in the project folder reads its data from there.
		if inProject && (provider == "rust" || provider == "jvm") && containerRuntimeAsset(provider, file.Path) {
			outputs.RuntimeFiles[file.Path] = true
			continue
		}
		ext := strings.ToLower(path.Ext(file.Path))
		if file.Path == a.Manifest.Icon || file.Path == a.Manifest.Index || ext == ".html" || ext == ".css" || ext == ".svg" || ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".webp" || ext == ".ico" || ext == ".woff" || ext == ".woff2" {
			outputs.RuntimeFiles[file.Path] = true
		}
		if sensitiveBuildPath(file.Path) {
			log.Printf("Warning: sensitive file %q is present in build %s", file.Path, a.Manifest.Name)
		}
	}
	if err := preparePlannedProviderPackage(ctx, *a, execution, &outputs); err != nil {
		return []Diagnostic{{Code: "invalid_provider_package", Path: providerProjectPath, Message: err.Error()}}, nil
	}
	authored := make([]File, 0, len(a.Files))
	for _, file := range a.Files {
		if !strings.HasPrefix(file.Path, plannedBuildPrefix) {
			authored = append(authored, file)
		}
	}
	manifest, _, err := buildPlannedManifest(a.Manifest, execution, a.Files, authored, outputs)
	if err != nil {
		return []Diagnostic{{Code: "invalid_build_output", Message: err.Error()}}, nil
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > installer.MaxManifestBytes {
		return []Diagnostic{{Code: "manifest_too_large", Message: "The built package manifest exceeds the supported limit."}}, nil
	}
	if err = writeFile(ctx, filepath.Join(a.TreeDir, "manifest.json"), raw, false); err != nil {
		return nil, err
	}
	normalized, err := installer.ReadInstalledManifest(a.TreeDir)
	if err != nil {
		return nil, err
	}
	a.Manifest = *normalized
	a.Files, err = scanArtifactTree(ctx, *a)
	return nil, err
}

func (w *Workspace) compileGoPlanned(ctx context.Context, a *Artifact, execution PlanExecution) (plannedOutputs, []Diagnostic, error) {
	result := plannedOutputs{RuntimeFiles: map[string]bool{}, NativeFiles: map[string][]string{}}
	if execution.Spec.ProfileID != "multidex.go/http" {
		return result, []Diagnostic{{Code: "unsupported_profile", Message: "The selected Go profile has no managed compiler adapter."}}, nil
	}
	program := execution.Environment.Executable
	before, _, err := digestRegular(ctx, program, 512<<20)
	if err != nil || before != execution.Environment.SHA256 {
		return result, nil, fmt.Errorf("pinned Go executable changed before compilation")
	}
	env, err := plannedBuildEnvironment(execution, plannedCacheRoot(*a, execution))
	if err != nil {
		return result, nil, err
	}
	for _, target := range execution.Spec.Targets {
		osName, _, _ := strings.Cut(target, "-")
		output := plannedBuildPrefix + target + "/app"
		if osName == "windows" {
			output += ".exe"
		}
		candidate := *a
		candidate.Manifest.Executable = map[string]string{osName: output}
		candidate.Manifest.Runtime.GoBuild = &installer.GoBuildRecipe{Entrypoint: execution.Spec.Entrypoint, Targets: []string{target}}
		diagnostics, compileErr := w.compileGoResolved(ctx, &candidate, program, env)
		if compileErr != nil || len(diagnostics) > 0 {
			return result, diagnostics, compileErr
		}
		result.RuntimeFiles[output], result.NativeFiles[output] = true, []string{target}
		result.Launches = append(result.Launches, plannedLaunch{Target: target, Executable: output})
		// The compiler completes go.mod and go.sum; the next target takes them.
		if a.Files, err = scanArtifactTree(ctx, *a); err != nil {
			return result, nil, err
		}
	}
	// Go can serve arbitrary project assets. Keep non-Go data conservatively;
	// omit editable Go source/toolchain inputs only under the explicit policy.
	for _, file := range a.Files {
		base := path.Base(file.Path)
		if file.Path == "manifest.json" || file.Path == projectRecipePath || strings.HasPrefix(file.Path, plannedBuildPrefix) || strings.HasSuffix(file.Path, ".go") || base == "go.mod" || base == "go.sum" {
			continue
		}
		result.RuntimeFiles[file.Path] = true
	}
	after, _, err := digestRegular(ctx, program, 512<<20)
	if err != nil || after != execution.Environment.SHA256 {
		return result, nil, errors.New("pinned Go executable changed during compilation")
	}
	return result, nil, nil
}
