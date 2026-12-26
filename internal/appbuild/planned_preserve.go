// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
)

// validatePreservedTargets verifies before compilation that preserving targets
// from execution.PreserveBase is sound: the base must be a verified QBOX 2
// package with included sources, matching provider/profile/entrypoint, exact
// byte-for-byte authored source equality, and intact preserved target entries.
func validatePreservedTargets(ctx context.Context, a Artifact, execution PlanExecution) ([]Diagnostic, error) {
	fail := func(code, message string) ([]Diagnostic, error) {
		return []Diagnostic{{Code: code, Message: message}}, nil
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	base := execution.PreserveBase
	if base == nil {
		return fail("preserve_base_missing", "Preserving existing compiled targets requires the verified base QBOX 2 source package.")
	}
	if base.Manifest.FormatVersion != qdex.Version2 || base.Manifest.Package == nil {
		return fail("preserve_base_unsupported", "Adding OS targets while preserving existing builds requires a QBOX 2 base package.")
	}
	pkg := base.Manifest.Package
	if pkg.Source.Policy != "include" || len(pkg.Source.Artifacts) == 0 {
		return fail("source_required_to_add_targets", "Cannot add OS targets while preserving existing builds because the base package does not include editable project sources.")
	}
	if digest, err := qdex.IncludedSourceSnapshotSHA256(pkg); err != nil || digest != pkg.Source.SnapshotSHA256 {
		return fail("preserve_base_invalid", "The base package source snapshot does not match its included source artifacts.")
	}
	if len(pkg.Components) != 1 {
		return fail("preserved_target_stack_mismatch", "Preserving targets requires a single-component QBOX 2 base package.")
	}
	component := pkg.Components[0]
	expectedProfile := strings.TrimPrefix(execution.Spec.ProfileID, execution.Spec.ProviderID+"/")
	if component.Provider.ID != execution.Spec.ProviderID || component.Provider.Version != execution.Spec.ProviderVersion || component.Profile != expectedProfile || (component.Role == "backend") != execution.Spec.Backend {
		return fail("preserved_target_stack_mismatch", "Preserved targets belong to a different stack or profile than this build plan.")
	}
	if recipeFile, ok := fileByPath(*base, projectRecipePath); ok {
		raw, err := verifiedFile(ctx, *base, recipeFile)
		if err != nil {
			return nil, err
		}
		var recipe struct {
			ProviderID string `json:"provider_id"`
			ProfileID  string `json:"profile_id"`
			Entrypoint string `json:"entrypoint"`
		}
		if err := json.Unmarshal(raw, &recipe); err != nil {
			return fail("preserve_base_invalid", "The base package portable recipe could not be decoded.")
		}
		if recipe.ProviderID != "" && recipe.ProviderID != execution.Spec.ProviderID || recipe.ProfileID != "" && recipe.ProfileID != execution.Spec.ProfileID || recipe.Entrypoint != "" && execution.Spec.Entrypoint != "" && recipe.Entrypoint != execution.Spec.Entrypoint {
			return fail("preserved_target_stack_mismatch", "Preserved targets differ from this plan's provider, profile or entrypoint.")
		}
	}
	artifactsByID := map[string]qdex.Artifact{}
	for _, art := range pkg.Artifacts {
		artifactsByID[art.ID] = art
	}
	baseAuthored := map[string]File{}
	for _, id := range pkg.Source.Artifacts {
		art, ok := artifactsByID[id]
		if !ok {
			return fail("preserve_base_invalid", "The base package references a missing source artifact.")
		}
		if art.Path == projectRecipePath || art.Path == "manifest.json" || art.Path == installer.SignatureName || isDependencyLock(art.Path) {
			continue
		}
		f, exists := fileByPath(*base, art.Path)
		if !exists || f.Bytes != art.Size || f.SHA256 != art.SHA256 {
			return fail("preserve_base_invalid", "A base package source file differs from its manifest digest: "+art.Path)
		}
		baseAuthored[art.Path] = f
	}
	currentAuthored := map[string]File{}
	for _, f := range a.Files {
		if f.Path == "manifest.json" || f.Path == installer.SignatureName || f.Path == projectRecipePath || strings.HasPrefix(f.Path, plannedBuildPrefix) || isDependencyLock(f.Path) {
			continue
		}
		currentAuthored[f.Path] = f
	}
	if !sameSourceMap(baseAuthored, currentAuthored) {
		return fail("source_changed_cannot_preserve_targets", fmt.Sprintf("Authored sources differ from the base package; cannot preserve pre-built artifacts for %s because they would not match the updated code. Keep sources unchanged to add OS targets, or rebuild without preserve_targets.", strings.Join(execution.Spec.PreserveTargets, ", ")))
	}
	baseTargets := map[string]bool{}
	for _, t := range pkg.Targets {
		baseTargets[t.ID] = true
	}
	baseLaunches := map[string]qdex.Launch{}
	for _, l := range pkg.Launches {
		baseLaunches[l.Target] = l
	}
	for _, target := range execution.Spec.PreserveTargets {
		if !baseTargets[target] {
			return fail("preserved_target_missing", "The base package does not contain preserved target "+target+".")
		}
		if execution.Spec.Backend || qdex.ContainerTarget(target) {
			if _, ok := baseLaunches[target]; !ok {
				return fail("preserved_target_missing", "The base package has no launch contract for preserved target "+target+".")
			}
		}
	}
	return nil, nil
}

func sameSourceMap(left, right map[string]File) bool {
	if len(left) != len(right) {
		return false
	}
	for name, a := range left {
		b, ok := right[name]
		if !ok || a.Bytes != b.Bytes || a.SHA256 != b.SHA256 {
			return false
		}
	}
	return true
}

// materializePreservedTargets extracts the exact verified build artifacts and
// launch/requirement records for execution.Spec.PreserveTargets from the
// immutable base package into a.TreeDir, rejecting any path collision or
// digest mismatch against the newly compiled targets.
func materializePreservedTargets(ctx context.Context, a Artifact, execution PlanExecution, outputs *plannedOutputs) ([]Diagnostic, error) {
	fail := func(code, message string) ([]Diagnostic, error) {
		return []Diagnostic{{Code: code, Message: message}}, nil
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	base := execution.PreserveBase
	if base == nil || base.Manifest.Package == nil {
		return fail("preserve_base_missing", "Preserving existing compiled targets requires the verified base QBOX 2 source package.")
	}
	pkg := base.Manifest.Package
	preservedSet := map[string]bool{}
	for _, target := range execution.Spec.PreserveTargets {
		preservedSet[target] = true
	}
	artifactsByID := map[string]qdex.Artifact{}
	for _, art := range pkg.Artifacts {
		artifactsByID[art.ID] = art
	}
	baseLaunches := map[string]qdex.Launch{}
	for _, l := range pkg.Launches {
		baseLaunches[l.Target] = l
	}
	referencedIDs := map[string]bool{}
	cwdPrefixes := map[string]bool{}
	for _, target := range execution.Spec.PreserveTargets {
		launch, ok := baseLaunches[target]
		if !ok {
			continue
		}
		if launch.Executable != "" {
			referencedIDs[launch.Executable] = true
		}
		if launch.Entrypoint != "" {
			referencedIDs[launch.Entrypoint] = true
		}
		if launch.Container != nil && launch.Container.ImageArtifact != "" {
			referencedIDs[launch.Container.ImageArtifact] = true
		}
		if launch.CWD != "" && launch.CWD != "." && strings.HasPrefix(launch.CWD, plannedBuildPrefix) {
			cwdPrefixes[strings.TrimSuffix(launch.CWD, "/")+"/"] = true
		}
	}
	selectedArtifacts := []qdex.Artifact{}
	for _, art := range pkg.Artifacts {
		intersect := intersectTargets(art.Targets, preservedSet)
		inCWD := false
		for prefix := range cwdPrefixes {
			if strings.HasPrefix(art.Path, prefix) {
				inCWD = true
				break
			}
		}
		if len(intersect) == 0 && !referencedIDs[art.ID] && !inCWD {
			continue
		}
		selectedArtifacts = append(selectedArtifacts, art)
	}
	sort.Slice(selectedArtifacts, func(i, j int) bool { return selectedArtifacts[i].Path < selectedArtifacts[j].Path })
	for _, art := range selectedArtifacts {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if err := validPath(art.Path); err != nil {
			return fail("preserve_base_invalid", "Preserved artifact path is invalid: "+art.Path)
		}
		baseFile, ok := fileByPath(*base, art.Path)
		if !ok || baseFile.Bytes != art.Size || baseFile.SHA256 != art.SHA256 {
			return fail("preserve_base_invalid", "Preserved artifact bytes differ from the base manifest: "+art.Path)
		}
		if strings.HasPrefix(art.Path, plannedBuildPrefix) {
			dest := filepath.Join(a.TreeDir, filepath.FromSlash(art.Path))
			if outputs.RuntimeFiles[art.Path] {
				return fail("preserved_target_path_collision", "Newly built target output collided with preserved artifact: "+art.Path)
			}
			if _, statErr := os.Lstat(dest); statErr == nil {
				return fail("preserved_target_path_collision", "Newly built target output collided with preserved file on disk: "+art.Path)
			}
			mode, err := sourceMode(ctx, *base, art.Path)
			if err != nil {
				return nil, err
			}
			if baseFile.Role == containerImageRole {
				src, err := containerSourcePath(ctx, *base, baseFile)
				if err != nil {
					return nil, err
				}
				if err := streamCopyRegular(ctx, src, dest, maxContainerImageBytes, &baseFile, true); err != nil {
					return nil, err
				}
			} else {
				raw, err := verifiedFile(ctx, *base, baseFile)
				if err != nil {
					return nil, err
				}
				if err := writeFile(ctx, dest, raw, true); err != nil {
					return nil, err
				}
			}
			if err := os.Chmod(dest, mode); err != nil {
				return nil, err
			}
		}
		outputs.RuntimeFiles[art.Path] = true
		if intersect := intersectTargets(art.Targets, preservedSet); len(intersect) > 0 {
			existing := outputs.NativeFiles[art.Path]
			for _, t := range intersect {
				if !slices.Contains(existing, t) {
					existing = append(existing, t)
				}
			}
			outputs.NativeFiles[art.Path] = existing
		}
	}
	for _, target := range execution.Spec.PreserveTargets {
		if !execution.Spec.Backend && !qdex.ContainerTarget(target) {
			continue
		}
		baseLaunch, ok := baseLaunches[target]
		if !ok {
			return fail("preserved_target_missing", "The base package has no launch contract for preserved target "+target+".")
		}
		restored := plannedLaunch{
			Target:      target,
			CWD:         baseLaunch.CWD,
			Args:        append([]string(nil), baseLaunch.Args...),
			RuntimeArgs: append([]string(nil), baseLaunch.RuntimeArgs...),
			Runtime:     baseLaunch.Runtime,
		}
		if baseLaunch.Container != nil {
			imageArt, ok := artifactsByID[baseLaunch.Container.ImageArtifact]
			if !ok {
				return fail("preserve_base_invalid", "Preserved container launch references a missing image artifact.")
			}
			c := *baseLaunch.Container
			c.ImageArtifact = imageArt.Path
			restored.Container = &c
		} else if baseLaunch.Executable != "" {
			exeArt, ok := artifactsByID[baseLaunch.Executable]
			if !ok {
				return fail("preserve_base_invalid", "Preserved launch references a missing executable artifact.")
			}
			restored.Executable = exeArt.Path
		} else if baseLaunch.Runtime != "" {
			entryArt, ok := artifactsByID[baseLaunch.Entrypoint]
			if !ok {
				return fail("preserve_base_invalid", "Preserved launch references a missing script entrypoint artifact.")
			}
			restored.Entrypoint = entryArt.Path
			for _, req := range pkg.Requirements.Runtime {
				if len(req.Targets) == 0 || slices.Contains(req.Targets, target) {
					r := cloneRequirement(req)
					r.Targets = []string{target}
					restored.Requirements = append(restored.Requirements, r)
				}
			}
			if len(restored.Requirements) == 0 {
				return fail("preserve_base_invalid", "Preserved runtime launch has no matching runtime requirement for "+target+".")
			}
		}
		outputs.Launches = append(outputs.Launches, restored)
	}
	outputs.PreservedBuildReqs = append(outputs.PreservedBuildReqs, filterRequirementsByTargets(pkg.Requirements.Build, preservedSet)...)
	outputs.PreservedNativeReqs = append(outputs.PreservedNativeReqs, filterRequirementsByTargets(pkg.Requirements.Native, preservedSet)...)
	outputs.PreservedExternalReqs = append(outputs.PreservedExternalReqs, filterRequirementsByTargets(pkg.Requirements.External, preservedSet)...)
	return nil, nil
}

func intersectTargets(targets []string, allowed map[string]bool) []string {
	out := []string{}
	for _, t := range targets {
		if allowed[t] {
			out = append(out, t)
		}
	}
	return out
}

func cloneRequirement(r qdex.Requirement) qdex.Requirement {
	copyReq := r
	if r.Provider != nil {
		p := *r.Provider
		copyReq.Provider = &p
	}
	copyReq.Targets = append([]string(nil), r.Targets...)
	return copyReq
}

func filterRequirementsByTargets(reqs []qdex.Requirement, preservedSet map[string]bool) []qdex.Requirement {
	out := []qdex.Requirement{}
	for _, req := range reqs {
		var targets []string
		if len(req.Targets) == 0 {
			for t := range preservedSet {
				targets = append(targets, t)
			}
			sort.Strings(targets)
		} else {
			targets = intersectTargets(req.Targets, preservedSet)
		}
		if len(targets) == 0 {
			continue
		}
		r := cloneRequirement(req)
		r.Targets = targets
		out = append(out, r)
	}
	return out
}
