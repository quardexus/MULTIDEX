// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package qdex

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

var ErrUnknownArchitecture = errors.New("legacy package has no proof of the requested CPU architecture")

// SelectPackageTarget is side-effect free and never substitutes another target.
// Only requirements relevant to runtime admission are checked; build SDKs are
// resolved by the build planner, not required to run an already built artifact.
func SelectPackageTarget(d *ManifestDocument, host HostCapabilities) (*TargetSelection, error) {
	if d == nil || !ValidTarget(host.Target) {
		return nil, errors.New("invalid package or host target")
	}
	if d.FormatVersion != Version && d.FormatVersion != Version2 {
		return nil, errors.New("unsupported package version")
	}
	if ContainerTarget(host.Target) && (d.FormatVersion != Version2 || host.ContainerTarget != host.Target) {
		return nil, errors.New("container target requires explicit verified daemon capabilities")
	}
	if err := validateCompatibility(d.Compatibility, d.FormatVersion == Version2); err != nil {
		return nil, err
	}
	if c := d.Compatibility; c != nil {
		if len(c.Targets) > 0 && !containsString(c.Targets, host.Target) {
			return nil, errors.New("package does not support the exact host target")
		}
		if c.MinHostVersion != "" && !SatisfiesMinimum(host.HostVersion, c.MinHostVersion) {
			return nil, errors.New("host version is below the package minimum or unknown")
		}
		for _, feature := range c.RequiredFeatures {
			if !containsString(host.Features, feature) {
				return nil, fmt.Errorf("required feature %q is unavailable", feature)
			}
		}
	}
	out := &TargetSelection{FormatVersion: d.FormatVersion, Target: host.Target, Index: d.Index, Source: d.SourceSummary()}
	if d.FormatVersion == Version {
		osName := strings.SplitN(host.Target, "-", 2)[0]
		if len(d.Platforms) > 0 {
			known, allowed := false, false
			for _, declared := range d.Platforms {
				p := strings.ToLower(strings.TrimSpace(declared))
				if p == "all" {
					continue
				}
				if p != "windows" && p != "linux" && p != "darwin" {
					return nil, errors.New("unknown legacy OS")
				}
				known = true
				allowed = allowed || p == osName
			}
			if known && !allowed {
				return nil, errors.New("legacy platform does not support host OS")
			}
		}
		if d.Index != "" && d.Command == "" && len(d.Executable) == 0 {
			if !SafePackagePath(d.Index) {
				return nil, errors.New("invalid legacy index")
			}
			return out, nil
		}
		if d.Compatibility == nil || !containsString(d.Compatibility.Targets, host.Target) {
			return nil, ErrUnknownArchitecture
		}
		out.LegacyExecutable, out.LegacyCommand = d.Executable[osName], d.Command
		if out.LegacyExecutable != "" && !SafePackagePath(out.LegacyExecutable) {
			return nil, errors.New("invalid legacy executable path")
		}
		if out.LegacyExecutable == "" && out.LegacyCommand == "" {
			return nil, errors.New("legacy launch is missing for the host OS")
		}
		return out, nil
	}
	p := d.Package
	if err := ValidatePackageV2(p, d.Compatibility); err != nil {
		return nil, err
	}
	var chosen *Target
	for _, target := range p.Targets {
		if target.ID == host.Target {
			copy := target
			chosen = &copy
		}
	}
	if chosen == nil {
		return nil, errors.New("exact target is not packaged")
	}
	if chosen.MinOSVersion != "" && !osVersionAtLeast(host.OSVersion, chosen.MinOSVersion) {
		return nil, errors.New("minimum OS version is not established")
	}
	if chosen.ABI != "" && chosen.ABI != host.ABI {
		return nil, errors.New("target ABI does not match")
	}
	for _, feature := range chosen.Features {
		if !containsString(host.Features, feature) {
			return nil, fmt.Errorf("target feature %q is unavailable", feature)
		}
	}
	for _, group := range [][]Requirement{p.Requirements.Runtime, p.Requirements.Native, p.Requirements.External} {
		for _, requirement := range group {
			if !requirement.Required || len(requirement.Targets) > 0 && !containsString(requirement.Targets, host.Target) {
				continue
			}
			version, found := host.Requirements[requirement.ID]
			if !found || version == "" || requirement.Version != "" && requirement.Version != version {
				return nil, fmt.Errorf("required environment %q version %q is not resolved", requirement.ID, requirement.Version)
			}
		}
	}
	for _, artifact := range p.Artifacts {
		if len(artifact.Targets) == 0 || containsString(artifact.Targets, host.Target) {
			out.Artifacts = append(out.Artifacts, artifact)
		}
	}
	if out.Index != "" {
		found := false
		for _, artifact := range out.Artifacts {
			found = found || artifact.Path == out.Index
		}
		if !found {
			return nil, errors.New("frontend index is unavailable for this target")
		}
	}
	for _, launch := range p.Launches {
		if launch.Target == host.Target {
			copy := launch
			out.Launch = &copy
		}
	}
	return out, nil
}

func osVersionAtLeast(actual, minimum string) bool {
	if !osVersion.MatchString(actual) || len(actual) > 64 {
		return false
	}
	a, b := strings.Split(actual, "."), strings.Split(minimum, ".")
	for i := 0; i < 4; i++ {
		x, y := "0", "0"
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if cmp := compareNumericIdentifier(x, y); cmp != 0 {
			return cmp > 0
		}
	}
	return true
}

// SelectPackageArchiveTarget may prove a v1 native CPU from the actual header.
// It does not rewrite the signed manifest or guess script/native dependencies.
func SelectPackageArchiveTarget(reader *zip.Reader, d *ManifestDocument, host HostCapabilities) (*TargetSelection, error) {
	selection, err := SelectPackageTarget(d, host)
	if !errors.Is(err, ErrUnknownArchitecture) {
		return selection, err
	}
	osName := strings.SplitN(host.Target, "-", 2)[0]
	filePath := d.Executable[osName]
	if !SafePackagePath(filePath) {
		return nil, err
	}
	files, indexErr := archiveFiles(reader)
	if indexErr != nil {
		return nil, indexErr
	}
	file := files[filePath]
	if file == nil {
		return nil, errors.New("legacy executable is missing")
	}
	proven, inspectErr := archiveNativeTargets(file)
	if inspectErr != nil {
		return nil, inspectErr
	}
	if !containsString(proven, host.Target) {
		return nil, ErrUnknownArchitecture
	}
	copy := *d
	c := Compatibility{Targets: []string{host.Target}}
	if d.Compatibility != nil {
		c = *d.Compatibility
		c.Targets = []string{host.Target}
	}
	copy.Compatibility = &c
	return SelectPackageTarget(&copy, host)
}

func archiveNativeTargets(file *zip.File) ([]string, error) {
	reader, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	// Header evidence needs no whole-binary allocation; never decompress an
	// unlimited payload merely to inspect architecture.
	header, err := io.ReadAll(io.LimitReader(reader, 1<<20))
	if err != nil {
		return nil, err
	}
	return NativeTargets(header)
}

// NativeTargets inspects PE/ELF/Mach-O headers, including universal Mach-O.
// This proves a declared machine type, not runtime execution or ABI readiness.
func NativeTargets(header []byte) ([]string, error) {
	if len(header) >= 20 && string(header[:4]) == "\x7fELF" {
		if header[4] != 2 {
			return nil, ErrUnknownArchitecture
		}
		var order binary.ByteOrder = binary.LittleEndian
		if header[5] == 2 {
			order = binary.BigEndian
		} else if header[5] != 1 {
			return nil, ErrUnknownArchitecture
		}
		switch order.Uint16(header[18:20]) {
		case 62:
			return []string{"linux-amd64"}, nil
		case 183:
			return []string{"linux-arm64"}, nil
		}
	}
	if len(header) >= 64 && string(header[:2]) == "MZ" {
		offset := uint64(binary.LittleEndian.Uint32(header[60:64]))
		if offset+6 <= uint64(len(header)) && string(header[offset:offset+4]) == "PE\x00\x00" {
			switch binary.LittleEndian.Uint16(header[offset+4 : offset+6]) {
			case 0x8664:
				return []string{"windows-amd64"}, nil
			case 0xaa64:
				return []string{"windows-arm64"}, nil
			}
		}
	}
	if len(header) >= 8 {
		magic := binary.BigEndian.Uint32(header[:4])
		var order binary.ByteOrder = binary.BigEndian
		if magic == 0xcffaedfe {
			order = binary.LittleEndian
		}
		if magic == 0xfeedfacf || magic == 0xcffaedfe {
			if target := machTarget(order.Uint32(header[4:8])); target != "" {
				return []string{target}, nil
			}
		}
		if magic == 0xcafebabe || magic == 0xcafebabf {
			count, width := uint64(binary.BigEndian.Uint32(header[4:8])), uint64(20)
			if magic == 0xcafebabf {
				width = 32
			}
			if count == 0 || count > 64 || 8+count*width > uint64(len(header)) {
				return nil, ErrUnknownArchitecture
			}
			var targets []string
			for i := uint64(0); i < count; i++ {
				target := machTarget(binary.BigEndian.Uint32(header[8+i*width:]))
				if target != "" && !containsString(targets, target) {
					targets = append(targets, target)
				}
			}
			if len(targets) > 0 {
				return targets, nil
			}
		}
	}
	return nil, ErrUnknownArchitecture
}

func machTarget(cpu uint32) string {
	switch cpu {
	case 0x01000007:
		return "darwin-amd64"
	case 0x0100000c:
		return "darwin-arm64"
	}
	return ""
}
