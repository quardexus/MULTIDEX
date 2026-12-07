// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/quardexus/multidex/internal/config"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

// stackInstallOptions derives admission exclusively from host inventory. Build
// toolchains are not runtime requirements: a packaged Go executable does not
// require a Go compiler on the machine where it is installed.
func (s *Server) stackInstallOptions(ctx context.Context, manifest *installer.Manifest, selected ...string) (installer.InstallOptions, error) {
	return s.resolveStackInstallOptions(ctx, manifest, nil, nil, selected...)
}

func (s *Server) resolveStackInstallOptions(ctx context.Context, manifest *installer.Manifest, pinned []string, onResolve func(string), selected ...string) (installer.InstallOptions, error) {
	target := runtime.GOOS + "-" + runtime.GOARCH
	if len(selected) > 0 && selected[0] != "" {
		target = selected[0]
	} else if manifest != nil && s.moduleLineages != nil {
		if prior, ok := s.moduleLineages.entry(manifest.Name); ok && !prior.Tombstoned && prior.ExecutionTarget != "" {
			target = prior.ExecutionTarget
		}
	}
	if !qdex.ValidTarget(target) {
		return installer.InstallOptions{}, &installer.AdmissionError{Code: "invalid_target", Detail: "Choose an exact supported execution target."}
	}
	options := installer.InstallOptions{Context: ctx, Host: qdex.HostCapabilities{Target: target, HostVersion: config.AppVersion, Requirements: map[string]string{}}, RuntimeExecutables: map[string]string{}}
	if manifest == nil || manifest.Package == nil || manifest.FormatVersion != qdex.Version2 {
		return options, nil
	}
	if qdex.ContainerTarget(target) {
		manager, err := s.developmentStackManager()
		if err != nil {
			return options, err
		}
		catalog, err := manager.AdminCatalog()
		if err != nil {
			return options, err
		}
		if catalog.Docker != nil && catalog.Docker.Status == "ready" && catalog.Docker.Target() != target {
			return options, &installer.AdmissionError{Code: "container_target_mismatch", Detail: "The chosen delivery target differs from the available Docker engine."}
		}
		environment, err := manager.ResolveDocker(ctx, catalog.Docker)
		if err != nil {
			return options, err
		}
		if environment.Target() != target {
			return options, &installer.AdmissionError{Code: "container_target_mismatch", Detail: "The chosen delivery target differs from the available Docker engine."}
		}
		options.Docker = environment
		options.Host.ContainerTarget = environment.Target()
		options.Host.OSVersion = environment.OSVersion
		return options, nil
	}
	needsResolver := false
	for _, requirement := range manifest.Package.Requirements.Runtime {
		needsResolver = needsResolver || len(requirement.Targets) == 0 || slices.Contains(requirement.Targets, target)
	}
	if !needsResolver {
		return options, nil
	}
	manager, err := s.developmentStackManager()
	if err != nil {
		return options, err
	}
	for _, requirement := range manifest.Package.Requirements.Runtime {
		if len(requirement.Targets) > 0 && !slices.Contains(requirement.Targets, target) {
			continue
		}
		providerID := requirement.ID
		if requirement.Provider != nil {
			providerID = requirement.Provider.ID
		}
		providerVersion := ""
		if requirement.Provider != nil {
			providerVersion = requirement.Provider.Version
		}
		provider, err := manager.ProviderVersion(providerID, providerVersion)
		if err != nil {
			if !requirement.Required {
				continue
			}
			return options, err
		}
		if requirement.Provider != nil && provider.Version != requirement.Provider.Version {
			if !requirement.Required {
				continue
			}
			return options, &installer.AdmissionError{Code: "provider_version_mismatch", Detail: "The required stack adapter version is not installed: " + providerID}
		}
		environment, err := resolveRequiredModuleRuntime(ctx, manager, providerID, requirement.ID, requirement.Version, pinned, manifest.Package.Requirements.Runtime, target)
		if err != nil {
			if !requirement.Required {
				continue
			}
			return options, err
		}
		path := environment.Executable
		// A JDK discovery probes javac; applications run with the sibling Java
		// runtime, whose actual version must agree before any package is staged.
		if providerID == "multidex.jvm" {
			exe := "java"
			if runtime.GOOS == "windows" {
				exe += ".exe"
			}
			probe := provider
			probe.VersionArgs = []string{"-version"}
			runtimeEnvironment, probeErr := stackmanager.ProbeExecutable(ctx, probe, filepath.Join(filepath.Dir(path), exe), stackmanager.Target{OS: runtime.GOOS, Arch: runtime.GOARCH})
			if probeErr != nil {
				return options, probeErr
			}
			if runtimeEnvironment.Version != environment.Version {
				return options, &installer.AdmissionError{Code: "runtime_version_mismatch", Detail: "Java and javac versions differ in the selected JDK."}
			}
			path = runtimeEnvironment.Executable
		}
		options.Host.Requirements[requirement.ID] = environment.Version
		if providerID == "multidex.dotnet" && (requirement.ID == "dotnet" || requirement.ID == "dotnet-aspnet") {
			options.Host.Requirements[requirement.ID] = requirement.Version
		}
		options.RuntimeExecutables[requirement.ID] = path
		if onResolve != nil {
			onResolve(environment.ID)
		}
	}
	// Native/external requirements and unknown OS/ABI/features intentionally
	// remain unresolved until their respective host probes provide evidence.
	// The shared selector will reject required constraints instead of trusting
	// author-supplied claims or silently replacing them with this host's values.
	return options, nil
}

func resolveModuleRuntime(ctx context.Context, manager *stackmanager.Manager, providerID, version string, pinned []string) (stackmanager.Environment, error) {
	if pinned == nil {
		return manager.ResolveRuntime(ctx, providerID, version)
	}
	catalog, err := manager.AdminCatalog()
	if err != nil {
		return stackmanager.Environment{}, err
	}
	for _, environment := range catalog.Environments {
		if environment.ProviderID == providerID && slices.Contains(pinned, environment.ID) && (version == "" || environment.Version == version) {
			return manager.ResolveRuntimeByID(ctx, environment.ID)
		}
	}
	return stackmanager.Environment{}, &stackmanager.Failure{Code: "runtime_missing", Message: "The runtime pinned by this installed application is unavailable; reinstall or explicitly select its environment."}
}

func resolveRequiredModuleRuntime(ctx context.Context, manager *stackmanager.Manager, providerID, requirement, version string, pinned []string, requirements []qdex.Requirement, target string) (stackmanager.Environment, error) {
	if providerID != "multidex.dotnet" || (requirement != "dotnet" && requirement != "dotnet-aspnet") {
		return resolveModuleRuntime(ctx, manager, providerID, version, pinned)
	}
	catalog, err := manager.AdminCatalog()
	if err != nil {
		return stackmanager.Environment{}, err
	}
	for _, environment := range catalog.Environments {
		if (pinned == nil || slices.Contains(pinned, environment.ID)) && stackmanager.DotnetRuntimeAvailable(environment, requirement, version) {
			all := true
			for _, other := range requirements {
				if other.Required && (len(other.Targets) == 0 || slices.Contains(other.Targets, target)) && other.Provider != nil && other.Provider.ID == "multidex.dotnet" && (other.ID == "dotnet" || other.ID == "dotnet-aspnet") && !stackmanager.DotnetRuntimeAvailable(environment, other.ID, other.Version) {
					all = false
				}
			}
			if !all {
				continue
			}
			if verified, err := manager.ResolveByID(ctx, environment.ID); err == nil {
				return verified, nil
			}
		}
	}
	return stackmanager.Environment{}, &stackmanager.Failure{Code: "runtime_missing", Message: "The exact .NET shared framework " + requirement + " " + version + " is unavailable. Prepare or attach a runtime environment containing it."}
}
