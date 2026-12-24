// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/quardexus/multidex/internal/qdex"
)

const (
	MaxLegacyDexArchiveBytes   int64  = 100 << 20
	MaxContainerImageBytes     uint64 = 8 << 30
	MaxContainerExpandedBytes  uint64 = (32 << 30) + MaxArchiveExpandedBytes
	MaxDexArchiveBytes         int64  = int64(MaxContainerExpandedBytes)
	MaxManifestBytes           int64  = 1 << 20
	MaxSignatureBytes          int64  = 4 << 20
	MaxArchiveEntries                 = 4096
	MaxCentralDirectoryBytes   uint64 = 8 << 20
	MaxArchiveEntryBytes       uint64 = 128 << 20
	MaxArchiveExpandedBytes    uint64 = 512 << 20
	MaxArchiveCompressionRatio        = 200
)

// preflightZipCentralDirectory bounds ZIP32/ZIP64 central-directory
// metadata before archive/zip allocates one zip.File object per attacker-
// supplied record. Multi-disk layouts remain unsupported.
func preflightZipCentralDirectory(path string) error {
	if !qdex.IsPackage(path) {
		return fmt.Errorf("package must have a .qbox extension")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return preflightZipFile(f)
}

// The caller retains the open snapshot; verification must not reopen its path.
func preflightZipFile(f *os.File) error {
	if f == nil {
		return fmt.Errorf("package file is required")
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < 22 || info.Size() > MaxDexArchiveBytes {
		return fmt.Errorf(".qbox must be a regular ZIP between 22 and %d bytes", MaxDexArchiveBytes)
	}
	if err := qdex.CheckZipDirectory(f, info.Size(), MaxArchiveEntries, MaxCentralDirectoryBytes); err != nil {
		return err
	}
	if info.Size() > MaxLegacyDexArchiveBytes {
		// A valid declared image is the only exception to the legacy whole-file
		// bound. Entry compressed sizes do not include ZIP prefixes/comments.
		reader, err := zip.NewReader(f, info.Size())
		if err != nil {
			return err
		}
		images, err := containerArchivePaths(reader.File)
		if err != nil {
			return err
		}
		if len(images) == 0 {
			return fmt.Errorf("ordinary package exceeds %d bytes", MaxLegacyDexArchiveBytes)
		}
	}
	return nil
}

func hashDexArchive(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxDexArchiveBytes {
		return "", fmt.Errorf(".qbox is not a bounded regular file")
	}
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(f, MaxDexArchiveBytes+1))
	if err != nil {
		return "", err
	}
	if written != info.Size() || written > MaxDexArchiveBytes {
		return "", fmt.Errorf(".qbox changed size while hashing")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func validateArchiveExpansion(files []*zip.File) error {
	if len(files) > MaxArchiveEntries {
		return fmt.Errorf("archive entry count %d exceeds limit %d", len(files), MaxArchiveEntries)
	}
	images, err := containerArchivePaths(files)
	if err != nil {
		return err
	}
	var total, ordinary, compressed uint64
	for _, file := range files {
		limit := MaxArchiveEntryBytes
		if images[file.Name] {
			limit = MaxContainerImageBytes
		}
		if file.UncompressedSize64 > limit {
			return fmt.Errorf("archive entry %q exceeds %d bytes", file.Name, limit)
		}
		canonicalName := strings.ReplaceAll(file.Name, "\\", "/")
		if file.UncompressedSize64 > 1<<20 && canonicalName != SignatureName && canonicalName != "manifest.json" {
			if file.CompressedSize64 == 0 || file.UncompressedSize64 > file.CompressedSize64*MaxArchiveCompressionRatio {
				return fmt.Errorf("archive entry %q exceeds compression ratio %d:1", file.Name, MaxArchiveCompressionRatio)
			}
		}
		if ^uint64(0)-total < file.UncompressedSize64 {
			return fmt.Errorf("archive expanded size overflows")
		}
		total += file.UncompressedSize64
		if !images[file.Name] {
			ordinary += file.UncompressedSize64
		}
		if ^uint64(0)-compressed < file.CompressedSize64 {
			return fmt.Errorf("compressed size overflows")
		}
		compressed += file.CompressedSize64
		if ordinary > MaxArchiveExpandedBytes {
			return fmt.Errorf("archive expanded size exceeds %d bytes", MaxArchiveExpandedBytes)
		}
		if total > MaxContainerExpandedBytes {
			return fmt.Errorf("archive expanded size exceeds %d bytes", MaxContainerExpandedBytes)
		}
	}
	if len(images) == 0 && compressed > uint64(MaxLegacyDexArchiveBytes) {
		return fmt.Errorf("ordinary package exceeds %d bytes", MaxLegacyDexArchiveBytes)
	}
	return nil
}

func containerPathsFromManifest(raw []byte) (map[string]bool, error) {
	images := map[string]bool{}
	var hint struct {
		FormatVersion string          `json:"format_version"`
		Package       *qdex.PackageV2 `json:"package"`
	}
	if err := json.Unmarshal(raw, &hint); err != nil {
		return images, nil
	}
	if hint.FormatVersion != qdex.Version2 || hint.Package == nil {
		return images, nil
	}
	doc, err := qdex.DecodePackageManifest(raw)
	if err != nil {
		return images, nil // no size exception; the normal manifest validator reports the malformed contract
	}
	for _, a := range doc.Package.Artifacts {
		if a.Role == "container-image" {
			if a.Size < 0 || uint64(a.Size) > MaxContainerImageBytes {
				return nil, fmt.Errorf("container image exceeds limit")
			}
			images[a.Path] = true
		}
	}
	return images, nil
}
func containerArchivePaths(files []*zip.File) (map[string]bool, error) {
	for _, f := range files {
		if f.Name == "manifest.json" {
			if f.UncompressedSize64 > uint64(MaxManifestBytes) {
				return nil, fmt.Errorf("manifest exceeds limit")
			}
			r, err := f.Open()
			if err != nil {
				return nil, err
			}
			raw, err := io.ReadAll(io.LimitReader(r, MaxManifestBytes+1))
			r.Close()
			if err != nil {
				return nil, err
			}
			return containerPathsFromManifest(raw)
		}
	}
	return map[string]bool{}, nil
}
func rootContainerPaths(root *os.Root) (map[string]bool, error) {
	raw, err := readRootRegularFileBounded(root, "manifest.json", MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	return containerPathsFromManifest(raw)
}
func payloadFileLimit(images map[string]bool, name string) uint64 {
	if images[name] {
		return MaxContainerImageBytes
	}
	return MaxArchiveEntryBytes
}
