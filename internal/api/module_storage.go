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
)

// ErrStorageUnavailable identifies a retriable failure of the app storage.
// Callers should keep the current edit session intact and let the user retry
// after the mapped drive, network share, or local volume becomes available.
var ErrStorageUnavailable = errors.New("app storage is unavailable")

// StorageUnavailableError retains the failing path and the original OS error
// while exposing a stable errors.Is target to the service and its tests.
type StorageUnavailableError struct {
	Path string
	Err  error
}

func (e *StorageUnavailableError) Error() string {
	return fmt.Sprintf("app storage is unavailable at %q; restore or reconnect it and retry: %v", e.Path, e.Err)
}

func (e *StorageUnavailableError) Unwrap() error { return e.Err }

func (e *StorageUnavailableError) Is(target error) bool {
	return target == ErrStorageUnavailable
}

// StorageUnavailable wraps a filesystem error without losing its platform
// detail (for example Windows BAD_NETPATH / NETWORK_UNREACHABLE).
func StorageUnavailable(path string, err error) error {
	if err == nil {
		err = ErrStorageUnavailable
	}
	return &StorageUnavailableError{Path: path, Err: err}
}

// ClassifyStorageError promotes filesystem failures that surface through a
// deeper install/build layer to the retriable storage category. Semantic
// errors (invalid manifest, compiler diagnostics, signature failures) are
// returned unchanged and may still go through the normal repair flow.
func ClassifyStorageError(path string, err error) error {
	if err == nil || errors.Is(err, ErrStorageUnavailable) {
		return err
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return StorageUnavailable(path, err)
	}
	return err
}

// RequireStorageDir is the structural reachability gate used before a build
// or before interpreting a missing child as "not installed". A disconnected
// SMB share can report an existing child as ErrNotExist, so the configured
// store root itself must be reachable first.
func RequireStorageDir(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return StorageUnavailable(path, err)
	}
	if !info.IsDir() {
		return StorageUnavailable(path, fmt.Errorf("path is not a directory"))
	}
	return nil
}

// TreeRevision fingerprints the installed tree, including manifest and signature.
func TreeRevision(root string) (string, error) {
	hash := sha256.New()
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		_, _ = io.WriteString(hash, filepath.ToSlash(rel))
		_, _ = hash.Write([]byte{0})
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(hash, file)
		closeErr := file.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
