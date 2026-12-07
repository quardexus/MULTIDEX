// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Manifest reading, validation, and normalization for .qbox packages.
package qboxstore

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/quardexus/multidex/internal/qdex"
	"io"
	"os"
	"path"
	"sort"
	"strings"
)

const MaxCatalogManifestSize = 1 << 20
const MaxCatalogArchiveEntries = 100000
const MaxContainerCatalogBytes int64 = (32 << 30) + (512 << 20)

// ReadManifest reads the bounded catalog envelope. When a full package block
// is present, its structure and actual artifact bytes are verified before
// deriving source availability. This does not authorize installation.
func ReadManifest(path string) (*Manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return readCatalogManifest(f, info.Size())
}

func readCatalogManifest(reader io.ReaderAt, size int64) (*Manifest, error) {
	return readCatalogManifestWithMode(reader, size, true)
}

func readCatalogManifestWithMode(reader io.ReaderAt, size int64, verifyArtifacts bool) (*Manifest, error) {
	if size < 0 || size > MaxContainerCatalogBytes {
		return nil, errors.New("catalog package exceeds total byte limit")
	}
	r, err := zip.NewReader(reader, size)
	if err != nil {
		return nil, fmt.Errorf("open .qbox: %w", err)
	}
	if len(r.File) > MaxCatalogArchiveEntries {
		return nil, errors.New("archive exceeds catalog entry limit")
	}
	var manifestFile *zip.File
	for _, file := range r.File {
		canonical := path.Clean(strings.ReplaceAll(file.Name, "\\", "/"))
		if !strings.EqualFold(strings.TrimPrefix(canonical, "/"), "manifest.json") {
			continue
		}
		if file.Name != "manifest.json" || manifestFile != nil || !file.Mode().IsRegular() {
			return nil, errors.New("ambiguous root manifest.json")
		}
		manifestFile = file
	}
	if manifestFile == nil {
		return nil, errors.New("manifest.json not found in .qbox package")
	}
	if manifestFile.UncompressedSize64 > MaxCatalogManifestSize {
		return nil, errors.New("manifest.json exceeds catalog size limit")
	}
	rc, err := manifestFile.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, MaxCatalogManifestSize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxCatalogManifestSize {
		return nil, errors.New("manifest.json exceeds catalog size limit")
	}
	m, err := decodeCatalogManifest(raw)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if _, present := fields["package"]; present {
		document, err := qdex.DecodePackageManifest(raw)
		if err != nil {
			return nil, fmt.Errorf("package contract: %w", err)
		}
		if err := validateCatalogArchiveBounds(r.File, document, size); err != nil {
			return nil, err
		}
		if verifyArtifacts {
			if err := qdex.VerifyPackageArtifacts(r, document); err != nil {
				return nil, fmt.Errorf("package artifacts: %w", err)
			}
		} else {
			if err := qdex.VerifyPackageStructure(r, document); err != nil {
				return nil, fmt.Errorf("package structure: %w", err)
			}
		}
		summary := document.SourceSummary()
		m.Source = &summary
		m.Requirements = &document.Package.Requirements
		m.Admission = &AdmissionConstraints{Targets: document.Package.Targets, Launches: []LaunchConstraints{}}
		for _, launch := range document.Package.Launches {
			m.Admission.Launches = append(m.Admission.Launches, LaunchConstraints{Target: launch.Target, Readiness: launch.Readiness, Shutdown: launch.Shutdown, Limits: launch.Limits, EnvRefs: launch.EnvRefs, Container: launch.Container})
		}
	} else {
		if m.Compatibility != nil {
			for _, target := range m.Compatibility.Targets {
				if qdex.ContainerTarget(target) {
					return nil, errors.New("container catalog requires a complete checked package")
				}
			}
		}
		if err := validateCatalogArchiveBounds(r.File, nil, size); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func validateCatalogArchiveBounds(files []*zip.File, doc *qdex.ManifestDocument, archiveSize int64) error {
	images := map[string]bool{}
	if doc != nil && doc.Package != nil {
		for _, a := range doc.Package.Artifacts {
			if a.Role == "container-image" {
				images[a.Path] = true
			}
		}
	}
	var total, ordinary, compressed uint64
	for _, f := range files {
		limit := uint64(128 << 20)
		if images[f.Name] {
			limit = uint64(qdex.MaxContainerImageBytes)
		}
		if f.UncompressedSize64 > limit {
			return errors.New("catalog archive entry exceeds role limit")
		}
		if total > uint64(MaxContainerCatalogBytes)-f.UncompressedSize64 {
			return errors.New("catalog archive expanded size exceeds limit")
		}
		total += f.UncompressedSize64
		if !images[f.Name] {
			ordinary += f.UncompressedSize64
		}
		if ordinary > 512<<20 {
			return errors.New("ordinary payload exceeds limit")
		}
		if f.CompressedSize64 > uint64(MaxContainerCatalogBytes)-compressed {
			return errors.New("compressed size exceeds limit")
		}
		compressed += f.CompressedSize64
	}
	if len(images) == 0 && (compressed > 100<<20 || archiveSize > 100<<20) {
		return errors.New("ordinary package exceeds 100 MiB")
	}
	return nil
}

func decodeCatalogManifest(raw []byte) (*Manifest, error) {
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("manifest must be an object")
	}
	var m Manifest
	// source is a derived DTO field, not an author manifest field. Preserve
	// acceptance of arbitrary legacy metadata with this name without using it.
	projection := raw
	_, sourcePresent := fields["source"]
	_, requirementsPresent := fields["requirements"]
	_, admissionPresent := fields["admission"]
	if sourcePresent || requirementsPresent || admissionPresent {
		delete(fields, "source")
		delete(fields, "requirements")
		delete(fields, "admission")
		projection, _ = json.Marshal(fields)
	}
	if err := json.Unmarshal(projection, &m); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	// This projection is generated only from verified package bytes. An
	// author-supplied top-level claim is never evidence of available sources.
	m.Source = nil
	m.Requirements = nil
	m.Admission = nil
	if _, present := fields["format_version"]; present && m.FormatVersion == "" {
		return nil, errors.New("format_version must be a non-empty version string")
	}
	if _, present := fields["compatibility"]; present && m.Compatibility == nil {
		return nil, errors.New("compatibility must be an object")
	}
	if _, present := fields["platforms"]; present {
		// Legacy v1 used null/[] to clear older presentation metadata. It is
		// unknown OS support, never evidence of native CPU portability.
		if m.FormatVersion == "2.0" {
			if len(m.Platforms) == 0 {
				return nil, errors.New("platforms must be a nonempty array")
			}
			if err := validateTokens(m.Platforms, 3, func(p string) bool { return supportedPlatforms[p] }, "platforms"); err != nil {
				return nil, err
			}
		} else {
			// Preserve normalization of known legacy OS names, duplicates and
			// the old "all" presentation marker without rewriting signed bytes.
			for _, platform := range m.Platforms {
				canonical := strings.ToLower(strings.TrimSpace(platform))
				if canonical != "all" && !supportedPlatforms[canonical] {
					return nil, fmt.Errorf("unsupported platform %q", platform)
				}
			}
			m.Platforms = normalizePlatforms(m.Platforms, nil, "")
		}
	}
	if err := validateManifest(&m); err != nil {
		return nil, err
	}
	normalizeManifest(&m)
	if err := validateManifest(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Duplicate JSON keys can make native and mirrored readers disagree. Reject
// them at every level rather than allowing the last value to silently win.
func rejectDuplicateJSONKeys(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var consume func(int) error
	consume = func(depth int) error {
		if depth > 128 {
			return errors.New("manifest nesting exceeds limit")
		}
		token, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("duplicate or invalid JSON key")
				}
				seen[name] = true
				if err := consume(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for d.More() {
				if err := consume(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected JSON delimiter")
		}
		_, err = d.Token()
		return err
	}
	if err := consume(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

func validateManifest(m *Manifest) error {
	if version := effectiveCatalogFormat(m.FormatVersion); version != "1.0" && version != "2.0" {
		return fmt.Errorf("unsupported catalog package format %q", version)
	}
	if m.FormatVersion == "2.0" && (m.Compatibility == nil || len(m.Compatibility.Targets) == 0) {
		return errors.New("QBOX2 requires nonempty compatibility targets")
	}
	if !validName(m.Name) {
		return fmt.Errorf("invalid manifest name %q", m.Name)
	}
	if !validVersion(m.Version) {
		return fmt.Errorf("invalid manifest version %q", m.Version)
	}
	if err := qdex.ValidateDependencies(m.Name, m.Dependencies); err != nil {
		return err
	}
	for _, platform := range m.Platforms {
		if !supportedPlatforms[platform] {
			return fmt.Errorf("unsupported platform %q in manifest", platform)
		}
	}
	if m.Compatibility != nil && len(m.Platforms) > 0 {
		for _, target := range m.Compatibility.Targets {
			if !contains(m.Platforms, qdex.TargetOS(target)) {
				return fmt.Errorf("target %q contradicts platforms", target)
			}
		}
	}
	return nil
}

func normalizeManifest(m *Manifest) {
	m.Platforms = normalizePlatforms(m.Platforms, m.Executable, m.Command)
	m.Runtime.Dependencies = normalizeDependencies(m.Runtime.Dependencies)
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
