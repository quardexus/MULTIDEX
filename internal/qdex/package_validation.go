// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package qdex

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

var packageToken = regexp.MustCompile(`^[a-z][a-z0-9]*(?:[._-][a-z0-9]+)*$`)
var packageHash = regexp.MustCompile(`^[a-f0-9]{64}$`)
var envName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
var osVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)(?:\.(0|[1-9][0-9]*)){0,3}$`)

func ValidTarget(target string) bool {
	for _, system := range []string{"windows", "linux", "darwin", "docker-linux", "docker-windows"} {
		if target == system+"-amd64" || target == system+"-arm64" {
			return true
		}
	}
	return false
}

func ContainerTarget(target string) bool {
	return strings.HasPrefix(target, "docker-") && ValidTarget(target)
}
func TargetOS(target string) string {
	return strings.SplitN(strings.TrimPrefix(target, "docker-"), "-", 2)[0]
}

// SafePackagePath is portable and rejects Windows aliases even on Unix hosts.
// No decoding, cleaning, or case-fold normalization can change signed paths.
func SafePackagePath(value string) bool {
	if value == "" || len(value) > 1024 || !utf8.ValidString(value) || strings.ContainsAny(value, "\\:\x00\r\n") || strings.HasPrefix(value, "/") || path.Clean(value) != value {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.TrimRight(segment, ". ") != segment {
			return false
		}
		for _, r := range segment {
			if r < 32 || strings.ContainsRune(`<>"|?*`, r) {
				return false
			}
		}
		base := strings.ToUpper(strings.SplitN(segment, ".", 2)[0])
		if base == "CON" || base == "PRN" || base == "AUX" || base == "NUL" || len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9' {
			return false
		}
	}
	return true
}

func validToken(s string) bool { return len(s) <= 128 && packageToken.MatchString(s) }
func textValid(s string, max int, required bool) bool {
	return len(s) <= max && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\r\n") && (!required || strings.TrimSpace(s) != "")
}
func tokenList(values []string, max int, validator func(string) bool) error {
	if len(values) > max {
		return errors.New("list exceeds limit")
	}
	seen := map[string]bool{}
	for _, value := range values {
		if !validator(value) || seen[value] {
			return fmt.Errorf("invalid or duplicate value %q", value)
		}
		seen[value] = true
	}
	return nil
}
func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
func validateCompatibility(c *Compatibility, modern bool) error {
	if c == nil {
		if modern {
			return errors.New("compatibility is required")
		}
		return nil
	}
	if modern && len(c.Targets) == 0 {
		return errors.New("QBOX2 requires exact compatibility targets")
	}
	if err := tokenList(c.Targets, 10, ValidTarget); err != nil {
		return fmt.Errorf("compatibility targets: %w", err)
	}
	if err := tokenList(c.RequiredFeatures, 64, validToken); err != nil {
		return fmt.Errorf("compatibility features: %w", err)
	}
	if c.MinHostVersion != "" && !ValidDependencyVersion(c.MinHostVersion) {
		return errors.New("min_host_version must be strict SemVer")
	}
	return nil
}
func providerValid(p ProviderPin) bool {
	return len(p.ID) <= 128 && (strings.Contains(p.ID, ".") || strings.Contains(p.ID, "/")) && validToken(strings.ReplaceAll(p.ID, "/", ".")) && ValidDependencyVersion(p.Version)
}

// ValidatePackageV2 validates both structure and referential integrity. It
// does not execute anything, infer installed runtimes, or trust author evidence.
func ValidatePackageV2(p *PackageV2, c *Compatibility) error {
	if p == nil {
		return errors.New("package is required")
	}
	if err := validateCompatibility(c, true); err != nil {
		return err
	}
	if len(p.Components) == 0 || len(p.Components) > 16 || len(p.Targets) == 0 || len(p.Targets) > 10 || len(p.Artifacts) == 0 || len(p.Artifacts) > 10000 || p.Launches == nil || p.Evidence == nil {
		return errors.New("package required arrays are missing or outside limits")
	}
	components, targets, artifacts, artifactPaths := map[string]Component{}, map[string]Target{}, map[string]Artifact{}, map[string]bool{}
	hasBackend := false
	for _, component := range p.Components {
		if !validToken(component.ID) || components[component.ID].ID != "" || !providerValid(component.Provider) || !validToken(component.Profile) || (component.Role != "frontend" && component.Role != "backend") {
			return errors.New("invalid or duplicate component")
		}
		components[component.ID] = component
		hasBackend = hasBackend || component.Role == "backend"
	}
	for _, target := range p.Targets {
		if !ValidTarget(target.ID) || targets[target.ID].ID != "" || !containsString(c.Targets, target.ID) || target.MinOSVersion != "" && (len(target.MinOSVersion) > 64 || !osVersion.MatchString(target.MinOSVersion)) || target.ABI != "" && !validToken(target.ABI) {
			return errors.New("invalid, duplicate or incompatible target")
		}
		if err := tokenList(target.Features, 64, validToken); err != nil {
			return err
		}
		targets[target.ID] = target
	}
	if len(targets) != len(c.Targets) {
		return errors.New("package targets must equal compatibility targets")
	}
	for _, artifact := range p.Artifacts {
		if !validToken(artifact.ID) || artifacts[artifact.ID].ID != "" || !SafePackagePath(artifact.Path) || artifact.Path == "manifest.json" || artifact.Path == "signature.json" || artifactPaths[strings.ToLower(artifact.Path)] || !packageHash.MatchString(artifact.SHA256) || artifact.Size < 0 || artifact.Size > 16<<30 || artifact.Targets == nil {
			return errors.New("invalid or duplicate artifact identity/path/digest/size")
		}
		if !containsString([]string{"executable", "script", "frontend", "source", "data", "library", "lock", "container-image"}, artifact.Role) {
			return errors.New("unknown artifact role")
		}
		if artifact.Component != "" && components[artifact.Component].ID == "" {
			return errors.New("artifact references unknown component")
		}
		if err := tokenList(artifact.Targets, 10, func(t string) bool { return targets[t].ID != "" }); err != nil {
			return err
		}
		if (artifact.Role == "executable" || artifact.Role == "library") && len(artifact.Targets) == 0 {
			return errors.New("native artifact cannot claim implicit portable targets")
		}
		if artifact.Role == "container-image" && (len(artifact.Targets) != 1 || !ContainerTarget(artifact.Targets[0])) {
			return errors.New("container image requires one exact container target")
		}
		artifacts[artifact.ID] = artifact
		artifactPaths[strings.ToLower(artifact.Path)] = true
	}
	for artifactPath := range artifactPaths {
		for parent := path.Dir(artifactPath); parent != "."; parent = path.Dir(parent) {
			if artifactPaths[parent] {
				return errors.New("artifact file/directory collision")
			}
		}
	}
	if p.Requirements.Build == nil || p.Requirements.Runtime == nil || p.Requirements.Native == nil || p.Requirements.External == nil {
		return errors.New("requirement categories must be explicit arrays")
	}
	requirements := map[string]Requirement{}
	for _, group := range [][]Requirement{p.Requirements.Build, p.Requirements.Runtime, p.Requirements.Native, p.Requirements.External} {
		if len(group) > 64 {
			return errors.New("too many requirements")
		}
		for _, requirement := range group {
			if requirement.Provider != nil {
				if !providerValid(*requirement.Provider) {
					return errors.New("invalid requirement provider pin")
				}
			}
			if !validToken(requirement.ID) || requirements[requirement.ID].ID != "" || requirement.Targets == nil || !textValid(requirement.Version, 128, false) || requirement.IntegritySHA256 != "" && !packageHash.MatchString(requirement.IntegritySHA256) {
				return errors.New("invalid or duplicate requirement")
			}
			if err := tokenList(requirement.Targets, 10, func(t string) bool { return targets[t].ID != "" }); err != nil {
				return err
			}
			if requirement.LockArtifact != "" && artifacts[requirement.LockArtifact].Role != "lock" {
				return errors.New("requirement lock must reference a lock artifact")
			}
			requirements[requirement.ID] = requirement
		}
	}
	launchTargets := map[string]bool{}
	for _, launch := range p.Launches {
		if targets[launch.Target].ID == "" || launchTargets[launch.Target] {
			return errors.New("invalid or duplicate launch target")
		}
		launchTargets[launch.Target] = true
		maxArgs := 255
		if launch.Runtime != "" {
			maxArgs = 254
		}
		if launch.CWD != "." && !SafePackagePath(launch.CWD) || launch.Args == nil || len(launch.Args)+len(launch.RuntimeArgs) > maxArgs || len(launch.EnvRefs) > 64 {
			return errors.New("invalid launch cwd/args/env")
		}
		argBytes := 0
		for _, arg := range append(append([]string{}, launch.RuntimeArgs...), launch.Args...) {
			if !textValid(arg, 8192, false) {
				return errors.New("invalid launch argument")
			}
			argBytes += len(arg)
		}
		if argBytes > 65536 {
			return errors.New("launch args exceed packet bound")
		}
		if launch.Container != nil {
			if !SatisfiesMinimum(c.MinHostVersion, "0.8.0") {
				return errors.New("container delivery requires min_host_version 0.8.0 or newer")
			}
			if err := validateContainerLaunch(launch, artifacts); err != nil {
				return err
			}
		} else if ContainerTarget(launch.Target) {
			return errors.New("container target requires a container launch")
		} else if (launch.Executable == "") == (launch.Runtime == "") {
			return errors.New("launch must choose executable OR runtime")
		}
		entry := launch.Executable
		if launch.Runtime != "" {
			found := false
			for _, requirement := range p.Requirements.Runtime {
				if requirement.ID == launch.Runtime && requirement.Required && (len(requirement.Targets) == 0 || containsString(requirement.Targets, launch.Target)) {
					found = true
				}
			}
			if !found {
				return errors.New("launch runtime must reference an applicable required runtime")
			}
			entry = launch.Entrypoint
		} else if launch.Entrypoint != "" || len(launch.RuntimeArgs) != 0 {
			return errors.New("native launch cannot declare a runtime entrypoint or runtime args")
		}
		a := artifacts[entry]
		if launch.Container == nil && (a.ID == "" || len(a.Targets) != 0 && !containsString(a.Targets, launch.Target) || launch.Executable != "" && a.Role != "executable" || launch.Runtime != "" && a.Role != "script") {
			return errors.New("launch artifact is missing, has the wrong role or target")
		}
		for key, ref := range launch.EnvRefs {
			if !envName.MatchString(key) || !validToken(ref) || !strings.Contains(ref, ".") || key == "PORT" && ref != "host.port" {
				return errors.New("launch env must reference host-owned values")
			}
		}
		if launch.Readiness.TimeoutMS < 1 || launch.Readiness.TimeoutMS > 600000 || launch.Readiness.Kind != "http" && launch.Readiness.Kind != "process" || launch.Readiness.Kind == "http" && launch.Readiness.Path != "/health" || launch.Readiness.Kind == "process" && launch.Readiness.Path != "" {
			return errors.New("invalid readiness contract; HTTP readiness is GET /health")
		}
		if launch.Shutdown.GraceMS < 0 || launch.Shutdown.GraceMS > 60000 || launch.Limits.MemoryBytes < 0 || launch.Limits.Processes < 0 || launch.Limits.Processes > 1024 {
			return errors.New("invalid process limits")
		}
	}
	for target := range targets {
		if (hasBackend || ContainerTarget(target)) != launchTargets[target] {
			return errors.New("backend and container targets require one launch; native frontend targets have none")
		}
	}
	if !packageHash.MatchString(p.Source.SnapshotSHA256) || p.Source.Artifacts == nil {
		return errors.New("source snapshot and artifact policy are required")
	}
	if err := tokenList(p.Source.Artifacts, 10000, func(id string) bool { return artifacts[id].ID != "" }); err != nil {
		return err
	}
	switch p.Source.Policy {
	case "include":
		if len(p.Source.Artifacts) == 0 || p.Source.Omission != nil {
			return errors.New("included source requires editable artifacts and no omission claim")
		}
		editable := false
		for _, id := range p.Source.Artifacts {
			role := artifacts[id].Role
			if role == "executable" || role == "library" || role == "container-image" {
				return errors.New("native binary is not editable project source")
			}
			editable = editable || role == "source" || role == "script" || role == "frontend"
		}
		if !editable {
			return errors.New("included source must contain editable project files")
		}
		if digest, err := IncludedSourceSnapshotSHA256(p); err != nil || digest != p.Source.SnapshotSHA256 {
			return errors.New("included source snapshot differs from its artifact records")
		}
	case "omit":
		if len(p.Source.Artifacts) != 0 || p.Source.Omission == nil || !textValid(p.Source.Omission.Reason, 1024, true) || !textValid(p.Source.Omission.ChoiceRef, 256, true) {
			return errors.New("source omission requires explicit user choice provenance")
		}
		for _, artifact := range artifacts {
			if artifact.Role == "source" {
				return errors.New("omitted source policy contradicts a source artifact")
			}
		}
	default:
		return errors.New("source policy must be include or omit")
	}
	if !packageHash.MatchString(p.Build.RecipeSHA256) || p.Build.Providers == nil || p.Build.Toolchains == nil || p.Build.Locks == nil || len(p.Build.Providers) > 64 || len(p.Build.Toolchains) > 64 {
		return errors.New("build provenance is missing or over limit")
	}
	pins := map[string]bool{}
	for _, group := range [][]ProviderPin{p.Build.Providers, p.Build.Toolchains} {
		for _, pin := range group {
			if !providerValid(pin) || pins[pin.ID] {
				return errors.New("invalid or duplicate build pin")
			}
			pins[pin.ID] = true
		}
	}
	for _, component := range components {
		found := false
		for _, pin := range p.Build.Providers {
			if pin == component.Provider {
				found = true
			}
		}
		if !found {
			return errors.New("component provider is not pinned by the build")
		}
	}
	if err := tokenList(p.Build.Locks, 128, func(id string) bool { return artifacts[id].Role == "lock" }); err != nil {
		return err
	}
	if len(p.Evidence) > 256 {
		return errors.New("too much evidence")
	}
	for _, evidence := range p.Evidence {
		a := artifacts[evidence.Artifact]
		if targets[evidence.Target].ID == "" || a.ID == "" || len(a.Targets) > 0 && !containsString(a.Targets, evidence.Target) || a.SHA256 != evidence.ArtifactSHA256 || evidence.SourceSHA256 != p.Source.SnapshotSHA256 || evidence.RecipeSHA256 != p.Build.RecipeSHA256 || !packageHash.MatchString(evidence.ReceiptSHA256) || !textValid(evidence.Issuer, 256, true) || !containsString([]string{"built", "runtime", "contract", "functional"}, evidence.Kind) || evidence.Tests == nil {
			return errors.New("evidence is not bound to this artifact/source/recipe")
		}
		if err := tokenList(evidence.Tests, 256, func(s string) bool { return textValid(s, 256, true) }); err != nil {
			return err
		}
	}
	if len(p.Extensions) > 32 {
		return errors.New("too many optional extensions")
	}
	for key, value := range p.Extensions {
		if !validToken(key) || !strings.Contains(key, ".") || len(value) == 0 || len(value) > 16384 || !json.Valid(value) {
			return errors.New("extensions require a namespaced key and bounded JSON")
		}
	}
	return nil
}

func sortedTargets(p *PackageV2) []string {
	values := make([]string, 0, len(p.Targets))
	for _, target := range p.Targets {
		values = append(values, target.ID)
	}
	sort.Strings(values)
	return values
}
