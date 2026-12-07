// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qdex"
)

func packageFileIndex(a Artifact) ([]File, error) {
	if a.Manifest.FormatVersion != qdex.Version2 {
		return append([]File{}, a.Files...), nil
	}
	if a.Manifest.Package == nil {
		return nil, fmt.Errorf("QBOX2 package block is missing")
	}
	wanted := map[string]bool{"manifest.json": true}
	for _, artifact := range a.Manifest.Package.Artifacts {
		wanted[artifact.Path] = true
	}
	result := []File{}
	for _, file := range a.Files {
		if wanted[file.Path] {
			result = append(result, file)
			delete(wanted, file.Path)
		}
	}
	if len(wanted) > 0 {
		return nil, fmt.Errorf("package manifest references missing indexed files")
	}
	return result, nil
}

// WithPackageTree materializes only the manifest's distribution allowlist.
// Source-less packages leave the editable sourcegit snapshot intact; omitted
// source files cannot reappear accidentally through a whole-directory pack.
func (w *Workspace) WithPackageTree(ctx context.Context, owner, ref string, fn func(Artifact) error) error {
	return w.WithTree(ctx, owner, ref, func(a Artifact) (resultErr error) {
		return withPackageArtifactTree(ctx, a, filepath.Join(w.root, ref), fn)
	})
}

func withPackageArtifactTree(ctx context.Context, a Artifact, tempParent string, fn func(Artifact) error) (resultErr error) {
	if a.Manifest.FormatVersion != qdex.Version2 {
		return fn(a)
	}
	files, err := packageFileIndex(a)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp(tempParent, "package-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(root)) }()
	tree := filepath.Join(root, a.Binding.App)
	if err := os.Mkdir(tree, 0700); err != nil {
		return err
	}
	if err := copyIndexedTree(ctx, a.TreeDir, tree, files); err != nil {
		return err
	}
	a.TreeDir = tree
	a.Files = files
	if err := fn(a); err != nil {
		return err
	}
	return checkContext(ctx)
}

// A package can target an OS other than this builder. Sealing proves archive
// bytes and signatures, not local runtime admission; install performs the
// independent target/environment checks before activating anything.
func verifyPlannedPackage(ctx context.Context, a Artifact) (installer.Manifest, error) {
	manifest, err := installer.VerifyPackageContract(ctx, a.DexPath)
	if err != nil {
		return installer.Manifest{}, err
	}
	files, err := packageFileIndex(a)
	if err != nil {
		return installer.Manifest{}, err
	}
	archive, err := zip.OpenReader(a.DexPath)
	if err != nil {
		return installer.Manifest{}, err
	}
	defer archive.Close()
	wanted := map[string]File{}
	for _, file := range files {
		wanted[file.Path] = file
	}
	for _, entry := range archive.File {
		if err := checkContext(ctx); err != nil {
			return installer.Manifest{}, err
		}
		if entry.FileInfo().IsDir() || entry.Name == installer.SignatureName {
			continue
		}
		file, ok := wanted[entry.Name]
		if !ok || entry.UncompressedSize64 != uint64(file.Bytes) {
			return installer.Manifest{}, fmt.Errorf("signed package content differs from prepared candidate: %s", entry.Name)
		}
		reader, err := entry.Open()
		if err != nil {
			return installer.Manifest{}, err
		}
		hash := sha256.New()
		count, copyErr := io.Copy(hash, &contextReader{ctx: ctx, reader: io.LimitReader(reader, file.Bytes+1)})
		closeErr := reader.Close()
		if copyErr != nil || closeErr != nil {
			return installer.Manifest{}, errors.Join(copyErr, closeErr)
		}
		if count != file.Bytes || hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
			return installer.Manifest{}, fmt.Errorf("signed package bytes differ from prepared candidate: %s", entry.Name)
		}
		delete(wanted, entry.Name)
	}
	if len(wanted) != 0 {
		return installer.Manifest{}, fmt.Errorf("signed package is missing prepared files")
	}
	return *manifest, nil
}
