// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var providerID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.[a-z0-9][a-z0-9.-]{0,94}$`)
var providerVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$`)
var sha256Pattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var supportedTargets = []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64"}

func ValidTarget(value string) bool {
	if strings.HasPrefix(value, "docker-") {
		return ValidContainerTarget(value)
	}
	for _, target := range supportedTargets {
		if value == target {
			return true
		}
	}
	return false
}

// PortableProfile reports whether a profile emits one OS-agnostic artifact set
// covering all supported desktop targets (Web, pure Python, pure Node.js, pure
// PHP). Unlike compiled cross-targets such as Go, users do not need to pick
// individual desktop OS/architecture checkboxes for these profiles.
func PortableProfile(profile Profile) bool {
	if profile.Output != "web" && profile.Output != "interpreted" {
		return false
	}
	for _, target := range supportedTargets {
		c, ok := findCapability(profile, target)
		if !ok || c.Build == "unavailable" {
			return false
		}
	}
	return true
}

// Builtins returns fresh descriptors; neither a caller nor a custom registry
// entry can mutate the canonical list for subsequent requests.
func Builtins(host Target) []Provider {
	type definition struct {
		id, name, entry, output string
		commands, args          []string
	}
	defs := []definition{
		{"web", "Web", "index.html", "web", nil, nil},
		{"node", "JavaScript / TypeScript · Node", "server.js", "interpreted", []string{"node"}, []string{"--version"}},
		{"go", "Go", ".", "binary", []string{"go"}, []string{"version"}},
		{"python", "Python", "server.py", "interpreted", []string{"python3", "python"}, []string{"--version"}},
		{"php", "PHP", "router.php", "interpreted", []string{"php"}, []string{"--version"}},
		{"dotnet", "C# / .NET", ".", "binary", []string{"dotnet"}, []string{"--version"}},
		{"jvm", "Java / Kotlin", ".", "interpreted", []string{"javac"}, []string{"-version"}},
		{"rust", "Rust", ".", "binary", []string{"rustc"}, []string{"--version"}},
		{"cpp", "C / C++ · CMake", ".", "binary", []string{"clang++", "g++", "cl"}, []string{"--version"}},
	}
	result := make([]Provider, 0, len(defs))
	for _, d := range defs {
		id := "multidex." + d.id
		profile := Profile{ID: id + "/http", Name: d.name, Backend: d.id != "web", RuntimeRequired: d.output == "interpreted", Entrypoint: d.entry, Output: d.output,
			Template: "stacks/" + d.id, Instructions: "stacks/" + d.id, Capabilities: []Capability{}}
		if d.id == "web" {
			profile.ID = id + "/static"
		}
		for _, target := range supportedTargets {
			c := Capability{Target: target, Build: "unavailable", Run: target == host.ID(), ReasonCode: "native_toolchain_required", Message: "This target requires a matching toolchain or remote builder."}
			if target == host.ID() {
				c.Build = "native"
				c.ReasonCode = ""
				c.Message = ""
			}
			if d.id == "web" || d.id == "go" || d.id == "node" || d.id == "python" || d.id == "php" {
				c.Build = "cross"
				c.ReasonCode = ""
				c.Message = ""
				if target == host.ID() {
					c.Build = "native"
				}
			}
			// Interpreted builds (Node, Python, PHP) are cross-platform when
			// their publish output contains no native binaries; the compiler
			// inspects every output file and rejects cross-target packaging
			// if native extensions (.node/.pyd/.so/.dll/.dylib/ELF/PE/Mach-O)
			// are present.
			profile.Capabilities = append(profile.Capabilities, c)
		}
		versionPattern := `([0-9]+\.[0-9]+(?:\.[0-9]+)?(?:[-+A-Za-z0-9.]*)?)`
		if d.id == "jvm" {
			versionPattern = `(?:javac|version)\s+"?([0-9]+(?:\.[0-9]+){0,2}(?:[-+A-Za-z0-9.]*)?)`
		}
		profiles := []Profile{profile}
		if d.id == "jvm" {
			profiles[0].Name = "Java / Kotlin · JVM"
			profiles[0].Variant = "Plain JVM"
			for _, kind := range []string{"maven", "gradle"} {
				variant := strings.ToUpper(kind[:1]) + kind[1:]
				project := profile
				project.ID = id + "/" + kind + "-http"
				project.Name = "Java / Kotlin · " + variant
				project.Variant = variant
				project.Capabilities = append([]Capability{}, profile.Capabilities...)
				profiles = append(profiles, project)
			}
		}
		if d.id == "php" {
			profiles[0].Variant = "Standard router"
			composer := profile
			composer.ID = id + "/composer-http"
			composer.Name = "PHP · locked Composer"
			composer.Variant = "Locked Composer"
			composer.Capabilities = append([]Capability{}, profile.Capabilities...)
			profiles = append(profiles, composer)
		}
		if d.id == "dotnet" {
			profiles[0].Variant = "Self-contained"
			dependent := profile
			dependent.ID = id + "/framework-dependent-http"
			dependent.Name = "C# / .NET · framework-dependent"
			dependent.Variant = "Framework-dependent"
			dependent.RuntimeRequired = true
			dependent.Capabilities = append([]Capability{}, profile.Capabilities...)
			profiles = append(profiles, dependent)
		}
		result = append(result, Provider{ID: id, Version: "1.0.0", Contract: ProviderContract, Name: d.name, Builtin: true, Profiles: profiles, ExecutableNames: append([]string{}, d.commands...), VersionArgs: append([]string{}, d.args...), VersionPattern: versionPattern, AllowedActions: []AllowedAction{}})
	}
	return result
}

// ProfileVariantLabel returns the concise implementation label for a profile
// belonging to a multi-profile provider, or empty for single-profile providers.
func ProfileVariantLabel(provider Provider, profile Profile) string {
	if len(provider.Profiles) <= 1 {
		return ""
	}
	if variant := strings.TrimSpace(profile.Variant); variant != "" {
		return variant
	}
	name := strings.TrimSpace(profile.Name)
	provName := strings.TrimSpace(provider.Name)
	if provName != "" && strings.HasPrefix(name, provName) {
		trimmed := strings.TrimLeft(strings.TrimPrefix(name, provName), " \t·-—:/")
		if trimmed != "" {
			return trimmed
		}
	}
	if name != "" && name != provName {
		return name
	}
	if _, suffix, ok := strings.Cut(profile.ID, "/"); ok && suffix != "" {
		return suffix
	}
	return profile.ID
}

// ValidateProvider rejects ambiguous or cyclic bootstrap declarations before
// anything is installed or any adapter executable is started.
func ValidateProvider(p Provider, registry []Provider) error {
	if err := ValidateProviderDescriptor(p); err != nil {
		return err
	}
	return validateProviderBootstrap(p, registry)
}

// ValidateProviderDescriptor checks the portable contract independently of
// registry availability. Installation additionally validates the bootstrap DAG.
func ValidateProviderDescriptor(p Provider) error {
	if !providerID.MatchString(p.ID) || !providerVersion.MatchString(p.Version) || p.Contract != ProviderContract || strings.TrimSpace(p.Name) == "" || len(p.Name) > 160 {
		return &Failure{Code: "invalid_provider", Message: "Provider identity, version, contract or name is invalid."}
	}
	if !p.Builtin && strings.HasPrefix(p.ID, "multidex.") {
		return &Failure{Code: "reserved_provider", Message: "The multidex namespace belongs to built-in providers."}
	}
	if len(p.Profiles) == 0 || len(p.Profiles) > 32 || len(p.ExecutableNames) > 16 || len(p.VersionArgs) > 16 || len(p.Bootstrap) > 32 {
		return &Failure{Code: "invalid_provider", Message: "Provider descriptor exceeds its bounds."}
	}
	seen := map[string]bool{}
	for _, profile := range p.Profiles {
		if !strings.HasPrefix(profile.ID, p.ID+"/") || len(profile.ID) > 160 || seen[profile.ID] || strings.TrimSpace(profile.Name) == "" || len(profile.Name) > 160 || len(profile.Variant) > 160 {
			return &Failure{Code: "invalid_profile", Message: "Profile IDs must be unique and owned by their provider."}
		}
		seen[profile.ID] = true
		if profile.Output != "web" && profile.Output != "binary" && profile.Output != "interpreted" {
			return &Failure{Code: "invalid_profile", Message: "Unknown build output kind."}
		}
		if profile.Output == "web" && (profile.Backend || profile.RuntimeRequired) {
			return &Failure{Code: "invalid_profile", Message: "A static web profile cannot require a backend runtime."}
		}
		if len(profile.Capabilities) == 0 || len(profile.Capabilities) > len(supportedTargets)+len(containerTargets) {
			return &Failure{Code: "invalid_profile", Message: "A profile requires a bounded target capability matrix."}
		}
		targets := map[string]bool{}
		for _, c := range profile.Capabilities {
			if !ValidTarget(c.Target) || targets[c.Target] {
				return &Failure{Code: "invalid_target", Message: "Unknown or repeated profile target."}
			}
			targets[c.Target] = true
			if c.Build != "native" && c.Build != "cross" && c.Build != "remote" && c.Build != "unavailable" {
				return &Failure{Code: "invalid_capability", Message: "Unknown target build capability."}
			}
		}
	}
	if !p.Builtin && (p.Adapter == nil || p.Adapter.Executable == "" || !sha256Pattern.MatchString(p.Adapter.SHA256)) {
		return &Failure{Code: "adapter_required", Message: "A custom provider requires an executable adapter and its exact SHA-256."}
	}
	if p.Adapter != nil {
		if len(p.Adapter.Arguments) > 32 {
			return &Failure{Code: "invalid_adapter", Message: "Provider adapter arguments exceed their bound."}
		}
		for _, argument := range p.Adapter.Arguments {
			if len(argument) > 4096 || strings.ContainsRune(argument, 0) {
				return &Failure{Code: "invalid_adapter", Message: "Invalid provider adapter argument."}
			}
		}
	}
	if p.VersionPattern != "" {
		if len(p.VersionPattern) > 512 {
			return &Failure{Code: "invalid_provider", Message: "Version expression is too long."}
		}
		if _, err := regexp.Compile(p.VersionPattern); err != nil {
			return &Failure{Code: "invalid_provider", Message: "Invalid version expression."}
		}
	}
	return nil
}

func validateProviderBootstrap(p Provider, registry []Provider) error {
	graph := map[string][]string{}
	for _, other := range registry {
		if other.ID != p.ID {
			graph[other.ID] = other.Bootstrap
		}
	}
	graph[p.ID] = p.Bootstrap
	visiting, done := map[string]bool{}, map[string]bool{}
	var visit func(string, []string) error
	visit = func(id string, chain []string) error {
		if visiting[id] {
			return &Failure{Code: "bootstrap_cycle", Message: "Provider bootstrap cycle: " + strings.Join(append(chain, id), " → ")}
		}
		if done[id] {
			return nil
		}
		deps, ok := graph[id]
		if !ok {
			return &Failure{Code: "bootstrap_unavailable", Message: "Missing bootstrap provider: " + strings.Join(append(chain, id), " → ")}
		}
		visiting[id] = true
		for _, dependency := range deps {
			if err := visit(dependency, append(chain, id)); err != nil {
				return err
			}
		}
		visiting[id] = false
		done[id] = true
		return nil
	}
	return visit(p.ID, nil)
}

// RankProfiles respects an explicit request, then recorded successful usage.
// Unknown/failed attempts never manufacture a recommendation.
func RankProfiles(providers []Provider, usage map[string]uint64, explicit string) ([]Profile, error) {
	profiles := []Profile{}
	for _, p := range providers {
		for _, profile := range p.Profiles {
			profiles = append(profiles, profile)
		}
	}
	if explicit != "" {
		found := false
		for _, p := range profiles {
			found = found || p.ID == explicit
		}
		if !found {
			return nil, &Failure{Code: "unknown_profile", Message: fmt.Sprintf("Requested build profile %q is not registered.", explicit)}
		}
	}
	sort.SliceStable(profiles, func(i, j int) bool {
		if profiles[i].ID == explicit && profiles[j].ID != explicit {
			return true
		}
		if profiles[j].ID == explicit {
			return false
		}
		return usage[profiles[i].ID] > usage[profiles[j].ID]
	})
	return profiles, nil
}
