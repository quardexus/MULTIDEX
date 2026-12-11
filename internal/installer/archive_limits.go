// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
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
	tailSize := info.Size()
	if tailSize > 22+65535 {
		tailSize = 22 + 65535
	}
	tail := make([]byte, tailSize)
	if _, err := f.ReadAt(tail, info.Size()-tailSize); err != nil && err != io.EOF {
		return fmt.Errorf("read ZIP directory footer: %w", err)
	}
	marker := []byte{'P', 'K', 0x05, 0x06}
	// A footer needs all 22 bytes. The same marker in the final comment
	// bytes is ordinary ZIP data and cannot start an end-of-directory record.
	index := bytes.LastIndex(tail[:len(tail)-22+len(marker)], marker)
	if index < 0 || len(tail)-index < 22 {
		return fmt.Errorf("ZIP end-of-directory record is missing")
	}
	eocd := tail[index:]
	commentBytes := int(binary.LittleEndian.Uint16(eocd[20:22]))
	if len(eocd) != 22+commentBytes {
		return fmt.Errorf("ZIP end-of-directory comment length is invalid")
	}
	disk := binary.LittleEndian.Uint16(eocd[4:6])
	directoryDisk := binary.LittleEndian.Uint16(eocd[6:8])
	onDisk := binary.LittleEndian.Uint16(eocd[8:10])
	total := binary.LittleEndian.Uint16(eocd[10:12])
	directoryBytes := binary.LittleEndian.Uint32(eocd[12:16])
	directoryOffset := binary.LittleEndian.Uint32(eocd[16:20])
	if disk != 0 || directoryDisk != 0 || onDisk != total {
		return fmt.Errorf("multi-disk ZIP packages are not supported")
	}
	count, dirBytes, dirOffset := uint64(total), uint64(directoryBytes), uint64(directoryOffset)
	if total == 0xffff || directoryBytes == 0xffffffff || directoryOffset == 0xffffffff {
		position := info.Size() - tailSize + int64(index)
		var locator [20]byte
		if position < 20 {
			return fmt.Errorf("ZIP64 locator missing")
		}
		if _, err = f.ReadAt(locator[:], position-20); err != nil {
			return err
		}
		if !bytes.Equal(locator[:4], []byte{'P', 'K', 6, 7}) || binary.LittleEndian.Uint32(locator[4:8]) != 0 || binary.LittleEndian.Uint32(locator[16:20]) != 1 {
			return fmt.Errorf("invalid ZIP64 locator")
		}
		offset := binary.LittleEndian.Uint64(locator[8:16])
		if offset > uint64(position-20) || uint64(position-20)-offset < 56 {
			return fmt.Errorf("ZIP64 directory outside package")
		}
		var record [56]byte
		if _, err = f.ReadAt(record[:], int64(offset)); err != nil {
			return err
		}
		if !bytes.Equal(record[:4], []byte{'P', 'K', 6, 6}) || binary.LittleEndian.Uint64(record[4:12]) != 44 || binary.LittleEndian.Uint32(record[16:20]) != 0 || binary.LittleEndian.Uint32(record[20:24]) != 0 {
			return fmt.Errorf("unsupported ZIP64 directory")
		}
		count = binary.LittleEndian.Uint64(record[32:40])
		if binary.LittleEndian.Uint64(record[24:32]) != count {
			return fmt.Errorf("multi-disk ZIP64 unsupported")
		}
		dirBytes, dirOffset = binary.LittleEndian.Uint64(record[40:48]), binary.LittleEndian.Uint64(record[48:56])
	}
	if count > MaxArchiveEntries {
		return fmt.Errorf("archive entry count %d exceeds limit %d", total, MaxArchiveEntries)
	}
	if dirBytes > MaxCentralDirectoryBytes {
		return fmt.Errorf("ZIP central directory exceeds %d bytes", MaxCentralDirectoryBytes)
	}
	if dirOffset > uint64(info.Size()) || dirBytes > uint64(info.Size())-dirOffset {
		return fmt.Errorf("ZIP central directory points outside the package")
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
