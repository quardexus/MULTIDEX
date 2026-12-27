// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/quardexus/dexus/dockerclient"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const plannedBuildPrefix = ".multidex-build/"
const qbox2MinimumHost = "0.8.0"

// PlanExecution is resolved by the shared host planner. It is never decoded
// from an apps.build request or a package author's choice_ref claim.
type PlanExecution struct {
	Spec                 stackmanager.BuildSpec
	Provider             stackmanager.Provider
	Environment          stackmanager.Environment
	Docker               *dockerclient.Environment
	PreserveBase         *Artifact // host-resolved verified base QBOX 2 artifact when Spec.PreserveTargets is non-empty
	PublisherAttestation string    // verified Quardexus ID attestation written into package.extensions
	cacheRoot            string    // owned, ephemeral compiler cache; never a tool argument
	containerJournalRoot string    // durable host-only receipt store; never packaged
	downloads            string    // dependencyStore of the workspace
}
type plannedLaunch struct {
	Target       string
	Executable   string
	Runtime      string
	Entrypoint   string
	CWD          string
	Args         []string
	RuntimeArgs  []string
	Requirements []qdex.Requirement    // host-verified runtime framework requirements
	Container    *qdex.ContainerLaunch // ImageArtifact is a path until manifest binding
}
type plannedOutputs struct {
	Launches        []plannedLaunch
	ProviderPackage *stackmanager.ProviderPackageDescriptor
	// RuntimeFiles is a complete allowlist produced by the adapter; source
	// omission never heuristically deletes executable scripts or frontend data.
	RuntimeFiles          map[string]bool
	NativeFiles           map[string][]string // output path -> exact target IDs
	PreservedBuildReqs    []qdex.Requirement
	PreservedNativeReqs   []qdex.Requirement
	PreservedExternalReqs []qdex.Requirement
}

func packageArtifactID(name string) string { return "file-" + digestBytes([]byte(name))[:24] }

// buildPlannedManifest binds actual indexed bytes to the chosen provider and
// targets. It returns the exact package-file allowlist; the full authored tree
// stays in sourcegit even when the user requested a source-less distribution.
func buildPlannedManifest(manifest installer.Manifest, execution PlanExecution, files, authored []File, outputs plannedOutputs) (installer.Manifest, map[string]bool, error) {
	spec := execution.Spec
	if spec.Source.Policy != "include" && spec.Source.Policy != "omit" {
		return manifest, nil, fmt.Errorf("a host-resolved source policy is required")
	}
	if spec.Source.Policy == "omit" && (spec.Source.ChoiceRef == "" || strings.TrimSpace(spec.Source.Reason) == "") {
		return manifest, nil, fmt.Errorf("source omission requires the explicit host decision")
	}
	if execution.Provider.ID != spec.ProviderID || execution.Provider.Version != spec.ProviderVersion {
		return manifest, nil, fmt.Errorf("build provider differs from the pinned plan")
	}
	if len(spec.Targets) == 0 {
		return manifest, nil, fmt.Errorf("an exact build target is required")
	}
	providerPin := qdex.ProviderPin{ID: spec.ProviderID, Version: spec.ProviderVersion}
	role, component := "frontend", "frontend"
	if spec.Backend {
		role, component = "backend", "backend"
	}
	profile := strings.TrimPrefix(spec.ProfileID, spec.ProviderID+"/")
	if outputs.ProviderPackage != nil {
		// A provider adapter is invoked over stdin by Stack Manager, never as
		// an HTTP module backend. Its informational page is the QBOX frontend.
		role, component, profile = "frontend", "frontend", "provider-adapter"
	}
	pkg := qdex.PackageV2{
		Components: []qdex.Component{{ID: component, Role: role, Provider: providerPin, Profile: profile}},
		Targets:    []qdex.Target{}, Artifacts: []qdex.Artifact{}, Launches: []qdex.Launch{},
		Requirements: qdex.Requirements{Build: []qdex.Requirement{}, Runtime: []qdex.Requirement{}, Native: []qdex.Requirement{}, External: []qdex.Requirement{}},
		Source:       qdex.Source{Policy: spec.Source.Policy, Artifacts: []string{}},
		Build:        qdex.Build{Providers: []qdex.ProviderPin{providerPin}, Toolchains: []qdex.ProviderPin{}, Locks: []string{}},
		Evidence:     []qdex.Evidence{},
	}
	recipe, _ := json.Marshal(spec)
	pkg.Build.RecipeSHA256 = digestBytes(recipe)
	buildTargets := stackmanager.BuildTargets(spec)
	buildNativeTargets := []string{}
	for _, target := range buildTargets {
		if !qdex.ContainerTarget(target) {
			buildNativeTargets = append(buildNativeTargets, target)
		}
	}
	usedReqIDs := map[string]bool{}
	if spec.ProviderID != "multidex.web" && len(buildNativeTargets) > 0 {
		if execution.Environment.ID != spec.EnvironmentID || execution.Environment.ProviderID != spec.ProviderID || execution.Environment.Version != spec.EnvironmentVersion {
			return manifest, nil, fmt.Errorf("build environment differs from the pinned plan")
		}
		// The runtime's version is opaque in requirements. ProviderPin versions
		// identify adapters, not arbitrary SDK release naming schemes.
		pkg.Requirements.Build = append(pkg.Requirements.Build, qdex.Requirement{ID: "build-sdk", Provider: &providerPin, Version: execution.Environment.Version, Required: true, Targets: buildNativeTargets, IntegritySHA256: execution.Environment.SHA256})
		usedReqIDs["build-sdk"] = true
	}
	for _, preserved := range outputs.PreservedBuildReqs {
		merged := false
		for i := range pkg.Requirements.Build {
			if sameRequirementBody(pkg.Requirements.Build[i], preserved) {
				for _, t := range preserved.Targets {
					if !slices.Contains(pkg.Requirements.Build[i].Targets, t) {
						pkg.Requirements.Build[i].Targets = append(pkg.Requirements.Build[i].Targets, t)
					}
				}
				merged = true
				break
			}
		}
		if merged {
			continue
		}
		req := cloneRequirement(preserved)
		suffix := "preserved"
		if len(req.Targets) > 0 {
			suffix = req.Targets[0]
		}
		req.ID = mintUniqueReqID(req.ID, suffix, usedReqIDs)
		usedReqIDs[req.ID] = true
		pkg.Requirements.Build = append(pkg.Requirements.Build, req)
	}
	for _, target := range spec.Targets {
		pkg.Targets = append(pkg.Targets, qdex.Target{ID: target})
	}
	index := map[string]File{}
	for _, file := range files {
		index[file.Path] = file
	}
	original := map[string]bool{}
	sourceFiles := []qdex.SourceFile{}
	for _, file := range authored {
		if file.Path == "manifest.json" || file.Path == installer.SignatureName {
			continue
		}
		if current, exists := index[file.Path]; !exists || current.SHA256 != file.SHA256 || current.Bytes != file.Bytes {
			return manifest, nil, fmt.Errorf("a build changed original source without recording its new snapshot: %s", file.Path)
		}
		original[file.Path] = true
		sourceFiles = append(sourceFiles, qdex.SourceFile{Path: file.Path, Size: file.Bytes, SHA256: file.SHA256})
	}
	var err error
	pkg.Source.SnapshotSHA256, err = qdex.SourceSnapshotSHA256(sourceFiles)
	if err != nil {
		return manifest, nil, err
	}
	if spec.Source.Policy == "omit" {
		pkg.Source.Omission = &qdex.SourceOmission{Reason: spec.Source.Reason, ChoiceRef: spec.Source.ChoiceRef}
	}
	launches := map[string]plannedLaunch{}
	for _, launch := range outputs.Launches {
		launches[launch.Target] = launch
	}
	packageFiles := map[string]bool{"manifest.json": true}
	names := make([]string, 0, len(index))
	for name := range index {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name == "manifest.json" || name == installer.SignatureName {
			continue
		}
		if spec.Source.Policy == "omit" && !outputs.RuntimeFiles[name] {
			continue
		}
		file := index[name]
		artifactRole := "data"
		if original[name] && spec.Source.Policy == "include" {
			artifactRole = "source"
		}
		if outputs.RuntimeFiles[name] {
			artifactRole = "frontend"
		}
		targets := append([]string{}, outputs.NativeFiles[name]...)
		if len(targets) > 0 {
			artifactRole = "library"
		}
		for _, launch := range outputs.Launches {
			if launch.Container != nil && launch.Container.ImageArtifact == name {
				artifactRole = "container-image"
			}
			if launch.Executable == name {
				artifactRole = "executable"
			}
			if launch.Entrypoint == name {
				artifactRole = "script"
			}
		}
		if isDependencyLock(name) {
			artifactRole = "lock"
		}
		artifact := qdex.Artifact{ID: packageArtifactID(name), Path: name, SHA256: file.SHA256, Size: file.Bytes, Role: artifactRole, Component: component, Targets: targets}
		pkg.Artifacts = append(pkg.Artifacts, artifact)
		packageFiles[name] = true
		if original[name] && spec.Source.Policy == "include" {
			pkg.Source.Artifacts = append(pkg.Source.Artifacts, artifact.ID)
		}
		if artifactRole == "lock" {
			pkg.Build.Locks = append(pkg.Build.Locks, artifact.ID)
		}
	}
	for name := range outputs.RuntimeFiles {
		if !packageFiles[name] {
			return manifest, nil, fmt.Errorf("required runtime artifact is missing: %s", name)
		}
	}
	for _, target := range spec.Targets {
		if outputs.ProviderPackage != nil {
			continue
		}
		if !spec.Backend && !qdex.ContainerTarget(target) {
			continue
		}
		launch, ok := launches[target]
		if !ok {
			return manifest, nil, fmt.Errorf("backend has no build output for %s", target)
		}
		entry := qdex.Launch{Target: target, CWD: ".", Args: append([]string{}, launch.Args...), Readiness: qdex.Readiness{Kind: "http", Path: "/health", TimeoutMS: 30000}, Shutdown: qdex.Shutdown{GraceMS: 0}, EnvRefs: map[string]string{"PORT": "host.port"}}
		if launch.CWD != "" {
			entry.CWD = launch.CWD
		}
		if launch.Container != nil {
			c := *launch.Container
			c.ImageArtifact = packageArtifactID(c.ImageArtifact)
			entry.Container, entry.EnvRefs = &c, nil
		} else if launch.Executable != "" {
			entry.Executable = packageArtifactID(launch.Executable)
		} else {
			entry.Runtime = launch.Runtime
			entry.Entrypoint = packageArtifactID(launch.Entrypoint)
			entry.RuntimeArgs = append([]string(nil), launch.RuntimeArgs...)
			reqs := make([]qdex.Requirement, 0, max(1, len(launch.Requirements)))
			if len(launch.Requirements) > 0 {
				for _, r := range launch.Requirements {
					cloned := cloneRequirement(r)
					if cloned.Provider == nil {
						p := providerPin
						cloned.Provider = &p
					}
					cloned.Targets = []string{target}
					reqs = append(reqs, cloned)
				}
			} else {
				p := providerPin
				reqs = append(reqs, qdex.Requirement{ID: launch.Runtime, Provider: &p, Version: execution.Environment.Version, Required: true, Targets: []string{target}})
			}
			for _, req := range reqs {
				idx := -1
				for i := range pkg.Requirements.Runtime {
					if pkg.Requirements.Runtime[i].ID == req.ID {
						idx = i
						break
					}
				}
				if idx >= 0 && sameRequirementBody(pkg.Requirements.Runtime[idx], req) {
					if !slices.Contains(pkg.Requirements.Runtime[idx].Targets, target) {
						pkg.Requirements.Runtime[idx].Targets = append(pkg.Requirements.Runtime[idx].Targets, target)
					}
					continue
				}
				if idx >= 0 || usedReqIDs[req.ID] {
					if req.ID != entry.Runtime {
						return manifest, nil, fmt.Errorf("incompatible runtime requirement %s across targets", req.ID)
					}
					if spec.ProviderID == "multidex.dotnet" && (req.ID == "dotnet" || req.ID == "dotnet-aspnet") {
						return manifest, nil, fmt.Errorf("incompatible .NET shared framework version for %s across targets", req.ID)
					}
					newID := mintUniqueReqID(req.ID, target, usedReqIDs)
					req.ID = newID
					entry.Runtime = newID
				}
				usedReqIDs[req.ID] = true
				pkg.Requirements.Runtime = append(pkg.Requirements.Runtime, req)
			}
		}
		pkg.Launches = append(pkg.Launches, entry)
	}
	for _, preserved := range outputs.PreservedNativeReqs {
		req := cloneRequirement(preserved)
		suffix := "preserved"
		if len(req.Targets) > 0 {
			suffix = req.Targets[0]
		}
		req.ID = mintUniqueReqID(req.ID, suffix, usedReqIDs)
		usedReqIDs[req.ID] = true
		pkg.Requirements.Native = append(pkg.Requirements.Native, req)
	}
	for _, preserved := range outputs.PreservedExternalReqs {
		req := cloneRequirement(preserved)
		suffix := "preserved"
		if len(req.Targets) > 0 {
			suffix = req.Targets[0]
		}
		req.ID = mintUniqueReqID(req.ID, suffix, usedReqIDs)
		usedReqIDs[req.ID] = true
		pkg.Requirements.External = append(pkg.Requirements.External, req)
	}
	if outputs.ProviderPackage != nil {
		if err := bindPlannedProviderExtension(&pkg, *outputs.ProviderPackage); err != nil {
			return manifest, nil, err
		}
	}
	if execution.PublisherAttestation != "" {
		ext, err := installer.EncodeAttestationExtension(execution.PublisherAttestation)
		if err != nil {
			return manifest, nil, fmt.Errorf("encode publisher attestation extension: %w", err)
		}
		if pkg.Extensions == nil {
			pkg.Extensions = map[string]json.RawMessage{}
		}
		pkg.Extensions[installer.QBOX2AttestationExtension] = ext
	}
	compat := qdex.Compatibility{Targets: append([]string{}, spec.Targets...), MinHostVersion: qbox2MinimumHost, RequiredFeatures: []string{}}
	if err := qdex.ValidatePackageV2(&pkg, &compat); err != nil {
		return manifest, nil, err
	}
	manifest.FormatVersion = qdex.Version2
	manifest.Package = &pkg
	manifest.Compatibility = &compat
	manifest.Command = ""
	manifest.Executable = nil
	manifest.Runtime.GoBuild = nil
	if spec.Backend && outputs.ProviderPackage == nil {
		manifest.Runtime.Mode = "binary"
	} else {
		manifest.Runtime.Mode = "web"
	}
	manifest.Platforms = []string{}
	for _, target := range spec.Targets {
		osName := qdex.TargetOS(target)
		found := false
		for _, platform := range manifest.Platforms {
			found = found || platform == osName
		}
		if !found {
			manifest.Platforms = append(manifest.Platforms, osName)
		}
	}
	return manifest, packageFiles, nil
}

func sameRequirementBody(a, b qdex.Requirement) bool {
	if a.Version != b.Version || a.Required != b.Required || a.IntegritySHA256 != b.IntegritySHA256 || a.LockArtifact != b.LockArtifact {
		return false
	}
	if (a.Provider == nil) != (b.Provider == nil) {
		return false
	}
	return a.Provider == nil || *a.Provider == *b.Provider
}

func mintUniqueReqID(baseID, suffix string, used map[string]bool) string {
	if baseID != "" && !used[baseID] {
		return baseID
	}
	candidate := baseID + "-" + suffix
	if !used[candidate] {
		return candidate
	}
	for i := 2; ; i++ {
		next := candidate + "-" + strconv.Itoa(i)
		if !used[next] {
			return next
		}
	}
}

func isDependencyLock(name string) bool {
	base := path.Base(name)
	switch base {
	case "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "go.sum", "requirements.lock", "poetry.lock", "uv.lock", "composer.lock", "packages.lock.json", "gradle.lockfile", "Cargo.lock":
		return true
	}
	return strings.HasPrefix(base, "packages.") && strings.HasSuffix(base, ".lock.json")
}
