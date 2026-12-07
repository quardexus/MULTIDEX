// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package qdex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

// SourceFile records an editable source path and its bytes, not a Git object ID.
// Included sources use their actual archive paths; omitted sources retain an
// attributable original-project snapshot which readers cannot byte-verify.
type SourceFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// SourceSnapshotSHA256 is SHA256 of compact JSON [{path,size,sha256},...]
// sorted by exact UTF-8 path. Select editable inputs, excluding generated files.
func SourceSnapshotSHA256(files []SourceFile) (string, error) {
	if len(files) == 0 || len(files) > 10000 {
		return "", errors.New("source file list missing or over limit")
	}
	copy := append([]SourceFile(nil), files...)
	seen := map[string]bool{}
	for _, file := range copy {
		if !SafePackagePath(file.Path) || file.Size < 0 || file.Size > 16<<30 || !packageHash.MatchString(file.SHA256) || seen[strings.ToLower(file.Path)] {
			return "", errors.New("invalid or duplicate source record")
		}
		seen[strings.ToLower(file.Path)] = true
	}
	sort.Slice(copy, func(i, j int) bool { return copy[i].Path < copy[j].Path })
	raw, err := json.Marshal(copy)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

// IncludedSourceSnapshotSHA256 binds the included snapshot to the exact
// artifact records the archive verifier subsequently checks against bytes.
func IncludedSourceSnapshotSHA256(p *PackageV2) (string, error) {
	if p == nil {
		return "", errors.New("package is missing")
	}
	artifacts := map[string]Artifact{}
	for _, artifact := range p.Artifacts {
		artifacts[artifact.ID] = artifact
	}
	files := make([]SourceFile, 0, len(p.Source.Artifacts))
	for _, id := range p.Source.Artifacts {
		artifact, ok := artifacts[id]
		if !ok {
			return "", errors.New("source artifact is missing")
		}
		files = append(files, SourceFile{Path: artifact.Path, Size: artifact.Size, SHA256: artifact.SHA256})
	}
	return SourceSnapshotSHA256(files)
}
