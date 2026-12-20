// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package installer handles .qbox package installation.
// A .qbox file is a zip archive containing manifest.json and module files.
package installer

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/quardexus/dexus/consolekit"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/modulekind"
	"github.com/quardexus/multidex/internal/qdex"
)

var supportedPlatforms = map[string]bool{
	"windows": true,
	"linux":   true,
	"darwin":  true,
	"all":     true,
}

var crossPlatformOS = []string{"windows", "linux", "darwin"}

// Manifest is the module descriptor inside a .qbox package.
type Manifest struct {
	FormatVersion string              `json:"format_version,omitempty"`
	Compatibility *qdex.Compatibility `json:"compatibility,omitempty"`
	Package       *qdex.PackageV2     `json:"package,omitempty"`
	Name          string              `json:"name"`
	DisplayName   string              `json:"display_name"`
	Version       string              `json:"version"`
	BasedOn       string              `json:"based_on,omitempty"`
	Description   string              `json:"description"`
	Category      string              `json:"category"`
	Type          string              `json:"type,omitempty"`
	Frontend      bool                `json:"frontend"`
	Icon          string              `json:"icon"`
	Autostart     bool                `json:"autostart"`
	Platforms     []string            `json:"platforms,omitempty"`
	Runtime       RuntimeInfo         `json:"runtime,omitempty"`
	// Dependencies names installed QBOX packages needed by this package.
	// This is separate from external runtimes and API capability permissions.
	Dependencies qdex.Dependencies `json:"dependencies,omitempty"`
	// Console is an optional package-owned interactive CLI. Its absence means
	// the Dexus host exposes lifecycle start/stop controls only.
	Console *consolekit.Declaration `json:"console,omitempty"`
	// Executable maps GOOS to the binary path inside the archive.
	// e.g. {"windows": "bin/example-server.exe", "linux": "bin/example-server"}
	Executable map[string]string `json:"executable,omitempty"`
	// Command is used for script-based modules (e.g. PHP).
	// Supports ${PORT} interpolation. Used when Executable is absent.
	Command string `json:"command,omitempty"`
	// Index is the entry-point HTML file for web-only modules (runtime.mode=web).
	Index string `json:"index,omitempty"`
	// API is the signed MDX capability declaration. Invalid declarations do
	// not prevent installation; the host disables their capability surface.
	API             *appcontract.Contracts `json:"api,omitempty"`
	packageDocument *qdex.ManifestDocument
}

// RuntimeInfo describes external runtime requirements for script-based or
// hybrid packages. Dependencies are metadata-only in the current installer.
type RuntimeInfo struct {
	Mode         string              `json:"mode,omitempty"`
	Dependencies []RuntimeDependency `json:"dependencies,omitempty"`
	// GoBuild is the signed managed compiler recipe. Unlike recovered executable
	// metadata, it also survives a first build failure and a later source reopen.
	GoBuild *GoBuildRecipe `json:"go_build,omitempty"`
	// StateFiles is a signed, exact allowlist of mutable regular files that a
	// native package may carry from the previous same-publisher installation.
	// It deliberately supports neither directories nor globs.
	StateFiles []string `json:"state_files,omitempty"`
}

// RuntimeDependency describes a tool/runtime expected on the target machine.
type RuntimeDependency struct {
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Version  string `json:"version,omitempty"`
	Required bool   `json:"required,omitempty"`
}

// Result is returned after a successful installation.
type Result struct {
	Manifest         Manifest
	InstallDir       string          // absolute path where the package was extracted
	Command          string          // command to register in dexus.yml
	IsWebOnly        bool            // true for web-only modules (no process to launch)
	StructuredLaunch *ResolvedLaunch // QBOX2 only; never serialize as a shell string
	ExecutionTarget  string          // selected native/container target, including static packages
}

// Install extracts a .qbox file into modulesDir/{name} and returns the install
// result. modulesDir must be absolute. A caller replacing a running package
// that declares runtime.state_files must stop/quiesce it before calling Install.
func Install(dexPath, modulesDir string) (*Result, error) {
	tx, err := StageInstall(dexPath, modulesDir)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := tx.Activate(); err != nil {
		return nil, err
	}
	result := tx.Result
	tx.Commit()
	return result, nil
}

// ReadManifestFromDex reads only the manifest.json from a .qbox file without extracting.
func ReadManifestFromDex(dexPath string) (*Manifest, error) {
	if err := preflightZipCentralDirectory(dexPath); err != nil {
		return nil, fmt.Errorf("preflight .qbox: %w", err)
	}
	r, err := zip.OpenReader(dexPath)
	if err != nil {
		return nil, fmt.Errorf("open .qbox: %w", err)
	}
	defer r.Close()
	if err := validateArchiveExpansion(r.File); err != nil {
		return nil, err
	}
	return readManifest(r)
}

// ── internal ──────────────────────────────────────────────────────────────────

func readManifest(r *zip.ReadCloser) (*Manifest, error) {
	for _, f := range r.File {
		if f.Name == "manifest.json" {
			if f.UncompressedSize64 > uint64(MaxManifestBytes) {
				return nil, fmt.Errorf("manifest.json exceeds %d bytes", MaxManifestBytes)
			}
			rc, err := f.Open()
			if err != nil {
				return nil, fmt.Errorf("open manifest.json: %w", err)
			}
			defer rc.Close()
			raw, err := io.ReadAll(io.LimitReader(rc, MaxManifestBytes+1))
			if err != nil || int64(len(raw)) > MaxManifestBytes {
				return nil, fmt.Errorf("read manifest.json within %d bytes", MaxManifestBytes)
			}
			m, err := decodeManifestStrict(raw)
			if err != nil {
				return nil, fmt.Errorf("parse manifest.json: %w", err)
			}
			return m, nil
		}
	}
	return nil, fmt.Errorf("manifest.json not found in .qbox package")
}

func validateManifest(m *Manifest) error {
	return validateManifestContract(m, false)
}

// NormalizeBuildDraftManifest validates host-owned project metadata before its
// compiler has produced a launch contract. It is not an installable package;
// package readers and installers always use the strict validator above.
func NormalizeBuildDraftManifest(m Manifest) (Manifest, error) {
	if m.FormatVersion != "1.0" || m.Package != nil || m.Command != "" || len(m.Executable) != 0 {
		return Manifest{}, fmt.Errorf("a build draft cannot declare a package launch contract")
	}
	if err := validateManifestContract(&m, true); err != nil {
		return Manifest{}, err
	}
	normalizeManifest(&m)
	return m, nil
}

func validateManifestContract(m *Manifest, draft bool) error {
	modern := m.FormatVersion == qdex.Version2
	if modern {
		if err := qdex.ValidatePackageV2(m.Package, m.Compatibility); err != nil {
			return err
		}
		if m.Command != "" || len(m.Executable) > 0 {
			return fmt.Errorf("QBOX2 cannot also specify legacy launch fields")
		}
	} else if err := qdex.ValidateVersion(m.FormatVersion); err != nil {
		return err
	}
	if !modern && m.Package != nil {
		return fmt.Errorf("package block requires QBOX2")
	}
	if m.Name == "" {
		return fmt.Errorf("manifest missing required field: name")
	}
	if m.Version == "" {
		return fmt.Errorf("manifest missing required field: version")
	}
	if !draft && !modern && m.Executable == nil && m.Command == "" && m.Index == "" {
		return fmt.Errorf("manifest must specify executable, command, or index")
	}
	if !isValidName(m.Name) {
		return fmt.Errorf("module name %q must be lowercase alphanumeric with dashes only", m.Name)
	}
	if err := qdex.ValidateDependencies(m.Name, m.Dependencies); err != nil {
		return err
	}
	if err := modulekind.Validate(m.Type); err != nil {
		return err
	}
	for _, platform := range m.Platforms {
		if !supportedPlatforms[platform] {
			return fmt.Errorf("unsupported platform %q in manifest", platform)
		}
	}
	if m.Console != nil {
		if err := m.Console.Validate(); err != nil {
			return fmt.Errorf("invalid console declaration: %w", err)
		}
		if !draft && m.Console.Interactive() && m.Executable == nil && strings.TrimSpace(m.Command) == "" && !(modern && len(m.Package.Launches) > 0) {
			return fmt.Errorf("native console declaration requires an executable or command")
		}
	}
	if m.API != nil && m.API.Current() != nil && m.API.Current().Console != nil {
		apiConsole := m.API.Current().Console
		manifestInteractive := m.Console != nil && m.Console.Interactive()
		if apiConsole.Supported && !manifestInteractive {
			return fmt.Errorf("api console.supported requires an interactive consolekit declaration")
		}
		if m.Console != nil && apiConsole.Supported != manifestInteractive {
			return fmt.Errorf("api console.supported (%v) disagrees with console declaration (%v)", apiConsole.Supported, manifestInteractive)
		}
	}
	if err := validateRuntimeStateFiles(m); err != nil {
		return err
	}
	if err := validateGoBuildManifest(m); err != nil {
		return err
	}
	return nil
}

func normalizeManifest(m *Manifest) {
	m.Type = modulekind.Normalize(m.Type)
	if m.FormatVersion != qdex.Version2 {
		m.Platforms = normalizePlatforms(m.Platforms, m.Executable, m.Command)
	}
	m.Runtime.Dependencies = normalizeDependencies(m.Runtime.Dependencies)
	sort.Strings(m.Runtime.StateFiles)
}

const maxRuntimeStateFiles = 32

var forbiddenRuntimeStateSuffixes = []string{
	".app", ".appimage", ".bat", ".bin", ".cmd", ".com", ".cpl",
	".dll", ".drv", ".dylib", ".exe", ".hta", ".jar", ".js", ".jse",
	".lnk", ".msi", ".msp", ".ocx", ".php", ".pl", ".ps1", ".psm1",
	".py", ".pyc", ".rb", ".scr", ".sh", ".so", ".sys", ".vbe", ".vbs",
	".wsf",
}

func validateRuntimeStateFiles(m *Manifest) error {
	if len(m.Runtime.StateFiles) == 0 {
		return nil
	}
	if len(m.Runtime.StateFiles) > maxRuntimeStateFiles {
		return fmt.Errorf("runtime.state_files lists %d paths (limit %d)", len(m.Runtime.StateFiles), maxRuntimeStateFiles)
	}
	// Mutable executable/script packages would turn an unsigned state file into
	// code. Keep the contract narrow: it is only available to a packaged native
	// executable, and copied files always lose executable permission as well.
	native := len(m.Executable) > 0 && strings.TrimSpace(m.Command) == ""
	if m.FormatVersion == qdex.Version2 && m.Package != nil {
		native = len(m.Package.Launches) > 0
		for _, launch := range m.Package.Launches {
			native = native && launch.Executable != "" && launch.Runtime == ""
		}
	}
	if !native {
		return fmt.Errorf("runtime.state_files requires an unambiguous native executable package")
	}

	seen := make(map[string]string, len(m.Runtime.StateFiles))
	for _, name := range m.Runtime.StateFiles {
		if err := validateSignedPath(name); err != nil {
			return fmt.Errorf("invalid runtime state path %q: %w", name, err)
		}
		if strings.EqualFold(name, "manifest.json") || strings.EqualFold(name, SignatureName) {
			return fmt.Errorf("invalid runtime state path %q: package metadata is immutable", name)
		}
		key := signedPathCollisionKey(name)
		if previous, exists := seen[key]; exists {
			return fmt.Errorf("ambiguous runtime state paths %q and %q", previous, name)
		}
		seen[key] = name
		if runtimeStatePathMayExecute(name) {
			return fmt.Errorf("invalid runtime state path %q: executable or script-like state is forbidden", name)
		}
		for _, executable := range m.Executable {
			executable = strings.ReplaceAll(executable, "\\", "/")
			if strings.EqualFold(executable, name) {
				return fmt.Errorf("invalid runtime state path %q: executable payloads are immutable", name)
			}
		}
	}
	return nil
}

func runtimeStatePathMayExecute(name string) bool {
	lower := strings.ToLower(path.Base(name))
	if strings.Contains(lower, ".so.") {
		return true
	}
	for _, suffix := range forbiddenRuntimeStateSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func normalizePlatforms(platforms []string, executable map[string]string, command string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(platforms))
	for _, platform := range platforms {
		platform = strings.ToLower(strings.TrimSpace(platform))
		if supportedPlatforms[platform] && !seen[platform] {
			seen[platform] = true
			result = append(result, platform)
		}
	}
	if len(result) == 0 && len(executable) > 0 {
		for platform := range executable {
			platform = strings.ToLower(strings.TrimSpace(platform))
			if supportedPlatforms[platform] && !seen[platform] {
				seen[platform] = true
				result = append(result, platform)
			}
		}
	}
	if len(result) == 0 && strings.TrimSpace(command) != "" {
		result = append(result, crossPlatformOS...)
	}
	sort.Strings(result)
	return result
}

func normalizeDependencies(deps []RuntimeDependency) []RuntimeDependency {
	result := make([]RuntimeDependency, 0, len(deps))
	seen := make(map[string]bool)
	for _, dep := range deps {
		dep.ID = strings.ToLower(strings.TrimSpace(dep.ID))
		dep.Label = strings.TrimSpace(dep.Label)
		dep.Version = strings.TrimSpace(dep.Version)
		if dep.ID == "" || seen[dep.ID] {
			continue
		}
		seen[dep.ID] = true
		if dep.Label == "" {
			dep.Label = dep.ID
		}
		result = append(result, dep)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ID < result[j].ID
	})
	return result
}

func isValidName(name string) bool {
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return len(name) > 0
}

func extractAll(r *zip.ReadCloser, destRoot *os.Root) error {
	for _, f := range r.File {
		if err := extractFile(f, destRoot); err != nil {
			return fmt.Errorf("extract %s: %w", f.Name, err)
		}
	}
	return nil
}

func extractFile(f *zip.File, destRoot *os.Root) error {
	// Standardize to forward slashes for cross-platform zip processing.
	// Some Windows-based zip tools (like Compress-Archive) use backslashes.
	name := strings.ReplaceAll(f.Name, "\\", "/")
	isDir := strings.HasSuffix(name, "/")
	validatedName := name
	if isDir {
		validatedName = strings.TrimSuffix(name, "/")
	}
	if err := validateSignedPath(validatedName); err != nil {
		return fmt.Errorf("illegal path in zip %q: %w", f.Name, err)
	}

	target := filepath.FromSlash(validatedName)

	if isDir {
		return destRoot.MkdirAll(target, 0755)
	}

	if err := destRoot.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}

	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	// A fresh stage must never contain an existing file. O_EXCL also prevents a
	// concurrent reparse-point/file substitution from redirecting an archive
	// entry to another path inside the rooted stage.
	out, err := destRoot.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, f.Mode().Perm())
	if err != nil {
		return err
	}
	defer out.Close()

	written, err := io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
	if err != nil {
		return err
	}
	if uint64(written) != f.UncompressedSize64 || uint64(written) > MaxContainerImageBytes {
		return fmt.Errorf("archive entry expanded size changed while extracting")
	}
	return nil
}

// InstalledCommand derives the package-authorized launch command without
// changing the installed tree. Compatibility startup uses it to validate a
// portable Dexus registry entry before granting the legacy tree execution.
func InstalledCommand(m *Manifest, installDir string) (command, executable string, err error) {
	if m == nil {
		return "", "", fmt.Errorf("manifest is required")
	}
	if m.FormatVersion == qdex.Version2 {
		return "", "", &AdmissionError{Code: "structured_launch_required", Detail: "QBOX2 requires InstalledLaunchWithOptions"}
	}
	if m.Executable != nil {
		// Pick binary for current OS.
		bin, ok := m.Executable[runtime.GOOS]
		if !ok {
			return "", "", fmt.Errorf("no executable for platform %q in manifest", runtime.GOOS)
		}
		// Make the binary executable on Unix.
		absPath := filepath.Join(installDir, bin)
		return absPath, absPath, nil
	}
	if m.Command != "" {
		// Script-based module — command is used as-is (supports ${PORT}).
		return m.Command, "", nil
	}
	// Web-only module — no server process needed; return empty command.
	return "", "", nil
}

func prepareExtractedExecutable(m *Manifest, root *os.Root) error {
	if m == nil || m.Executable == nil {
		return nil
	}
	name, ok := m.Executable[runtime.GOOS]
	if !ok {
		return fmt.Errorf("no executable for platform %q in manifest", runtime.GOOS)
	}
	file, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return fmt.Errorf("open extracted executable: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect extracted executable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("extracted executable is not a regular file")
	}
	if runtime.GOOS != "windows" {
		if err := file.Chmod(0755); err != nil {
			return fmt.Errorf("mark extracted executable executable: %w", err)
		}
	}
	clearDarwinQuarantineFile(file)
	return nil
}
