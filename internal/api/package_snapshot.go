// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/securematerial"
)

// dexPackageSnapshot is a private, immutable-for-the-install-operation copy of
// an input package. In particular, no later stage reopens a caller-controlled
// upload/download path (which may live on SMB) after its signature was checked.
type dexPackageSnapshot struct {
	Path   string
	SHA256 [sha256.Size]byte
}

func hashDexPackage(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxDexSize {
		return "", fmt.Errorf("package snapshot is not a bounded regular file")
	}
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(file, maxDexSize+1))
	if err != nil {
		return "", err
	}
	if written != info.Size() || written > maxDexSize {
		return "", fmt.Errorf("package snapshot changed while hashing")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (s *Server) snapshotDexPackage(sourcePath string) (_ dexPackageSnapshot, err error) {
	if !qdex.IsPackage(sourcePath) {
		return dexPackageSnapshot{}, fmt.Errorf("package must have a .qbox extension")
	}
	root := s.securityDir
	if root == "" {
		root, err = os.MkdirTemp("", "multidex-security-")
		if err != nil {
			return dexPackageSnapshot{}, fmt.Errorf("create private package snapshot root: %w", err)
		}
		defer func() {
			if err != nil {
				_ = os.RemoveAll(root)
			}
		}()
	}
	dir := filepath.Join(root, "package-snapshots")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("create private package snapshot directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("protect package snapshot directory: %w", err)
	}

	source, err := os.Open(sourcePath)
	if err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("open package candidate: %w", err)
	}
	defer source.Close()
	before, err := source.Stat()
	if err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("inspect package candidate: %w", err)
	}
	if !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > maxDexSize {
		return dexPackageSnapshot{}, fmt.Errorf("package candidate must be a regular file between 1 and %d bytes", maxDexSize)
	}

	tmp, err := os.CreateTemp(dir, ".candidate-*.qbox")
	if err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("create package snapshot: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		_ = tmp.Close()
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("protect package snapshot: %w", err)
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(source, maxDexSize+1))
	if copyErr != nil {
		return dexPackageSnapshot{}, fmt.Errorf("copy package snapshot: %w", copyErr)
	}
	if written != before.Size() || written > maxDexSize {
		return dexPackageSnapshot{}, fmt.Errorf("package candidate changed size while being snapshotted")
	}
	after, err := source.Stat()
	if err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("reinspect package candidate: %w", err)
	}
	if !os.SameFile(before, after) || after.Size() != before.Size() {
		return dexPackageSnapshot{}, fmt.Errorf("package candidate changed while being snapshotted")
	}
	if err := tmp.Sync(); err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("sync package snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("close package snapshot: %w", err)
	}
	if err := securematerial.SyncDirectory(dir); err != nil {
		return dexPackageSnapshot{}, fmt.Errorf("sync package snapshot directory: %w", err)
	}
	var digest [sha256.Size]byte
	copy(digest[:], hash.Sum(nil))
	keep = true
	return dexPackageSnapshot{Path: tmpPath, SHA256: digest}, nil
}

func (snapshot dexPackageSnapshot) Close() error {
	if snapshot.Path == "" {
		return nil
	}
	err := os.Remove(snapshot.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
