// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package installer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/quardexus/dexus/dockerclient"
	"github.com/quardexus/multidex/internal/qdex"
)

// InstallOptions is a host-resolved admission snapshot, never package supplied.
// Environment preparation and user authorization happen before this boundary.
type InstallOptions struct {
	Context            context.Context
	Host               qdex.HostCapabilities
	RuntimeExecutables map[string]string
	Docker             *dockerclient.Environment
}

type AdmissionError struct {
	Code   string
	Detail string
}

func (e *AdmissionError) Error() string { return e.Code + ": " + e.Detail }

type ResolvedLaunch struct {
	Target     string                   `json:"target"`
	Executable string                   `json:"executable"`
	Args       []string                 `json:"args"`
	WorkDir    string                   `json:"workdir"`
	EnvRefs    map[string]string        `json:"env_refs,omitempty"`
	Readiness  qdex.Readiness           `json:"readiness"`
	Shutdown   qdex.Shutdown            `json:"shutdown"`
	Limits     qdex.Limits              `json:"limits,omitempty"`
	Container  *dockerclient.ModuleSpec `json:"container,omitempty"`
}

func (l *ResolvedLaunch) Argv() []string {
	if l == nil {
		return nil
	}
	return append([]string{l.Executable}, l.Args...)
}

func frozenInstallOptions(options InstallOptions) InstallOptions {
	if options.Context == nil {
		options.Context = context.Background()
	}
	options.Host.Features = append([]string(nil), options.Host.Features...)
	requirements := map[string]string{}
	for k, v := range options.Host.Requirements {
		requirements[k] = v
	}
	options.Host.Requirements = requirements
	executables := map[string]string{}
	for k, v := range options.RuntimeExecutables {
		executables[k] = v
	}
	options.RuntimeExecutables = executables
	if options.Docker != nil {
		copy := *options.Docker
		options.Docker = &copy
	}
	return options
}

// ValidateInstallOptions checks a host admission snapshot before a caller
// stops/replaces the current module. It neither requires an installation
// directory nor stages/activates files. Docker checks are read-only discovery
// verification; package signatures and actual artifact bytes are checked by
// the archive boundary independently.
func ValidateInstallOptions(manifest *Manifest, options InstallOptions) error {
	if manifest == nil {
		return fmt.Errorf("manifest required")
	}
	if manifest.FormatVersion != qdex.Version2 {
		return qdex.ValidateVersion(manifest.FormatVersion)
	}
	options = frozenInstallOptions(options)
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	document, err := qdex.DecodePackageManifest(raw)
	if err != nil {
		return err
	}
	_, err = admitQBOX2(document, options)
	return err
}

func admitQBOX2(document *qdex.ManifestDocument, options InstallOptions) (*qdex.TargetSelection, error) {
	if document.Package != nil && len(document.Package.Extensions["multidex.stack-provider"]) > 0 {
		return nil, &AdmissionError{Code: "provider_registration_required", Detail: "Stack-provider packages are registered by the development manager and cannot run as ordinary modules."}
	}
	if options.Host.Target == "" {
		return nil, &AdmissionError{Code: "host_capabilities_required", Detail: "QBOX2 requires explicit host target and resolved environment"}
	}
	if qdex.ContainerTarget(options.Host.Target) {
		var manifest Manifest
		if err := json.Unmarshal(document.Raw, &manifest); err != nil {
			return nil, err
		}
		if err := ValidateContainerModuleAPI(&manifest, options.Host.Target); err != nil {
			return nil, err
		}
		if options.Docker == nil || options.Docker.Target() != options.Host.Target || options.Host.ContainerTarget != options.Host.Target {
			return nil, &AdmissionError{Code: "docker_environment_required", Detail: "Container installation requires the explicitly selected verified daemon target"}
		}
		if err := dockerclient.Verify(options.Context, *options.Docker); err != nil {
			return nil, err
		}
	} else if options.Host.Target != runtime.GOOS+"-"+runtime.GOARCH {
		return nil, &AdmissionError{Code: "target_mismatch", Detail: "installation target differs from this host"}
	}
	if err := options.Context.Err(); err != nil {
		return nil, err
	}
	selection, err := qdex.SelectPackageTarget(document, options.Host)
	if err != nil {
		return nil, &AdmissionError{Code: "package_incompatible", Detail: err.Error()}
	}
	if selection.Launch != nil && selection.Launch.Runtime != "" {
		path := options.RuntimeExecutables[selection.Launch.Runtime]
		if !filepath.IsAbs(path) {
			return nil, &AdmissionError{Code: "runtime_unavailable", Detail: "required runtime has no resolved absolute executable"}
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, &AdmissionError{Code: "runtime_unavailable", Detail: "resolved runtime executable is not a regular file"}
		}
	}
	return selection, nil
}

// InstalledLaunchWithOptions returns exact argv for registration and restart.
// It does not resolve unknown runtimes or grant arbitrary environment values.
func InstalledLaunchWithOptions(m *Manifest, installDir string, options InstallOptions) (*ResolvedLaunch, error) {
	if m == nil {
		return nil, fmt.Errorf("manifest required")
	}
	if m.FormatVersion != qdex.Version2 {
		return nil, &AdmissionError{Code: "legacy_launch", Detail: "legacy packages use InstalledCommand"}
	}
	options = frozenInstallOptions(options)
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	document, err := qdex.DecodePackageManifest(raw)
	if err != nil {
		return nil, err
	}
	selection, err := admitQBOX2(document, options)
	if err != nil {
		return nil, err
	}
	return resolveQBOX2Launch(selection, installDir, options)
}

func resolveQBOX2Launch(selection *qdex.TargetSelection, installDir string, options InstallOptions) (*ResolvedLaunch, error) {
	if selection.Launch == nil {
		return nil, nil
	}
	if !filepath.IsAbs(installDir) {
		return nil, fmt.Errorf("install directory must be absolute")
	}
	launch := selection.Launch
	root, err := os.OpenRoot(installDir)
	if err != nil {
		return nil, err
	}
	cwd, err := root.Open(filepath.FromSlash(launch.CWD))
	root.Close()
	if err != nil {
		return nil, fmt.Errorf("launch working directory: %w", err)
	}
	info, err := cwd.Stat()
	cwd.Close()
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("launch working directory is not a directory")
	}
	artifacts := map[string]qdex.Artifact{}
	for _, a := range selection.Artifacts {
		artifacts[a.ID] = a
	}
	out := &ResolvedLaunch{Target: selection.Target, Args: append([]string{}, launch.Args...), WorkDir: filepath.Join(installDir, filepath.FromSlash(launch.CWD)), Readiness: launch.Readiness, Shutdown: launch.Shutdown, Limits: launch.Limits}
	if launch.Container != nil {
		image := artifacts[launch.Container.ImageArtifact]
		out.Executable = options.Docker.Executable
		out.Args = []string{}
		out.Container = &dockerclient.ModuleSpec{Environment: *options.Docker, ArchivePath: filepath.Join(installDir, filepath.FromSlash(image.Path)), ArchiveSHA256: image.SHA256, ImageID: launch.Container.ImageID, Target: selection.Target, Port: launch.Container.Port, DataPath: launch.Container.DataPath, Args: append([]string{}, launch.Args...), GraceMS: launch.Shutdown.GraceMS, MemoryBytes: launch.Limits.MemoryBytes, Processes: launch.Limits.Processes}
		if err := out.Container.Validate(); err != nil {
			return nil, err
		}
		return out, nil
	}
	if launch.Runtime != "" {
		out.Executable = options.RuntimeExecutables[launch.Runtime]
		entry := filepath.Join(installDir, filepath.FromSlash(artifacts[launch.Entrypoint].Path))
		prefix := append([]string{}, launch.RuntimeArgs...)
		prefix = append(prefix, entry)
		out.Args = append(prefix, out.Args...)
	} else {
		out.Executable = filepath.Join(installDir, filepath.FromSlash(artifacts[launch.Executable].Path))
	}
	if len(launch.EnvRefs) > 0 {
		out.EnvRefs = map[string]string{}
		for key, ref := range launch.EnvRefs {
			out.EnvRefs[key] = ref
		}
	}
	return out, nil
}

func prepareQBOX2Executable(selection *qdex.TargetSelection, root *os.Root) error {
	if selection.Launch == nil || selection.Launch.Executable == "" {
		return nil
	}
	name := ""
	for _, artifact := range selection.Artifacts {
		if artifact.ID == selection.Launch.Executable {
			name = artifact.Path
		}
	}
	file, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("native launch is not a regular file")
	}
	if runtime.GOOS != "windows" {
		if err := file.Chmod(0755); err != nil {
			return err
		}
	}
	clearDarwinQuarantineFile(file)
	return nil
}
