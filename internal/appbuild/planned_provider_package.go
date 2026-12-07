// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/stackmanager"
)

const providerProjectPath = "stack-provider.json"

// The editable descriptor uses generated executable paths; artifact IDs are
// assigned only after compilation and indexing of the exact signed bytes.
func preparePlannedProviderPackage(ctx context.Context, a Artifact, execution PlanExecution, outputs *plannedOutputs) error {
	if _, ok := fileByPath(a, providerProjectPath); !ok {
		return nil
	}
	raw, err := readPlannedProviderResource(ctx, a, providerProjectPath)
	if err != nil {
		return err
	}
	var descriptor stackmanager.ProviderPackageDescriptor
	if err := decodeBoundedBuildJSON(raw, &descriptor); err != nil {
		return fmt.Errorf("invalid stack-provider.json: %w", err)
	}
	if descriptor.Schema != stackmanager.ProviderPackageSchema || descriptor.Provider.Builtin || descriptor.Provider.Adapter != nil || a.Manifest.Type != "tool" || descriptor.Provider.Version != a.Manifest.Version {
		return fmt.Errorf("a provider project must be a tool with matching versions and a portable custom-provider descriptor")
	}
	if !a.Manifest.Frontend || a.Manifest.Index == "" {
		return fmt.Errorf("a provider tool requires an informational index.html frontend; its adapter is not an HTTP module")
	}
	if _, err := readPlannedProviderResource(ctx, a, a.Manifest.Index); err != nil {
		return fmt.Errorf("provider information page: %w", err)
	}
	if len(descriptor.Adapters) == 0 || len(descriptor.Adapters) > 6 || len(descriptor.Adapters) != len(execution.Spec.Targets) {
		return fmt.Errorf("provider adapters must match the complete selected native target set")
	}
	// Each adapter must be actual compiler output for that target. Authored
	// executables, another target's file and interpreted launchers cannot claim
	// executable-adapter conformance merely by naming a file.
	var adapter *stackmanager.Adapter
	for _, target := range execution.Spec.Targets {
		name := descriptor.Adapters[target]
		if !stackmanager.ValidTarget(target) || qdex.ContainerTarget(target) || validPath(name) != nil || !strings.HasPrefix(name, plannedBuildPrefix) {
			return fmt.Errorf("provider adapter target or output path is invalid: %s", target)
		}
		matched := false
		for _, launch := range outputs.Launches {
			matched = matched || launch.Target == target && launch.Executable == name && launch.Container == nil && launch.Runtime == ""
		}
		file, ok := fileByPath(a, name)
		if !matched || !ok || !outputs.RuntimeFiles[name] || !slices.Contains(outputs.NativeFiles[name], target) {
			return fmt.Errorf("provider adapter is not a generated native executable for %s", target)
		}
		adapter = &stackmanager.Adapter{Executable: filepath.Join(a.TreeDir, filepath.FromSlash(name)), SHA256: file.SHA256, Arguments: descriptor.Arguments}
	}
	p := descriptor.Provider
	p.Adapter = adapter
	if err := stackmanager.ValidateProviderDescriptor(p); err != nil {
		return err
	}
	for _, profile := range p.Profiles {
		for _, name := range []string{profile.Template, profile.Instructions} {
			if name == providerProjectPath || strings.HasPrefix(name, plannedBuildPrefix) {
				return fmt.Errorf("provider resources must name separate authored files")
			}
			if _, err := readPlannedProviderResource(ctx, a, name); err != nil {
				return err
			}
			// These are runtime data for the provider, even in a source-omitted
			// distribution. Omitting project source cannot remove its instructions.
			outputs.RuntimeFiles[name] = true
		}
	}
	outputs.ProviderPackage = &descriptor
	// The signed extension is the installed descriptor. Its editable input is
	// build-only source, even when a language adapter conservatively retains
	// arbitrary data files for ordinary application runtimes.
	delete(outputs.RuntimeFiles, providerProjectPath)
	return nil
}

func readPlannedProviderResource(ctx context.Context, a Artifact, name string) ([]byte, error) {
	file, ok := fileByPath(a, name)
	if !ok || validPath(name) != nil || file.Bytes <= 0 || file.Bytes > 256<<10 {
		return nil, fmt.Errorf("provider resource must be a captured UTF-8 file of at most 256 KiB: %s", name)
	}
	raw, err := readInterpretedSource(ctx, a, name)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) || strings.TrimSpace(string(raw)) == "" {
		return nil, fmt.Errorf("provider resource must contain UTF-8 text: %s", name)
	}
	return raw, nil
}

func bindPlannedProviderExtension(pkg *qdex.PackageV2, descriptor stackmanager.ProviderPackageDescriptor) error {
	bound := make(map[string]string, len(descriptor.Adapters))
	for target, name := range descriptor.Adapters {
		found := false
		for _, artifact := range pkg.Artifacts {
			if artifact.Path == name && artifact.Role == "executable" && slices.Contains(artifact.Targets, target) {
				bound[target], found = artifact.ID, true
			}
		}
		if !found {
			return fmt.Errorf("provider adapter is absent from the package artifact index for %s", target)
		}
	}
	descriptor.Adapters = bound
	raw, err := json.Marshal(descriptor)
	if err != nil {
		return err
	}
	pkg.Extensions = map[string]json.RawMessage{stackmanager.ProviderPackageExtension: raw}
	return nil
}
