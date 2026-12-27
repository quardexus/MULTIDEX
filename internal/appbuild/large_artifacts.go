// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/securematerial"
)

const containerImageRole = "container-image"
const maxContainerImageBytes int64 = 8 << 30
const maxContainerImagesBytes uint64 = 32 << 30

// These bytes are a private sourcegit indirection, not a package payload. The
// commit's sourceMessage binds the role, path, original size/hash and Git entry.
func containerPointer(f File) []byte {
	return []byte("multidex-container-image/1\nsha256:" + f.SHA256 + "\nsize:" + strconv.FormatInt(f.Bytes, 10) + "\n")
}

func containerFileAllowed(a Artifact, name string) bool {
	// A BuildSpec is resolved by the host, never decoded from author tool args.
	// Its reserved output path is the only pre-manifest image exception.
	if a.BuildSpec != nil {
		for _, target := range a.BuildSpec.Targets {
			if qdex.ContainerTarget(target) && name == plannedBuildPrefix+target+"/image.tar" {
				return true
			}
		}
	}
	if a.Manifest.Package != nil && a.Signature.Valid && a.Signature.Present && hashPattern.MatchString(a.PackageSHA256) {
		for _, artifact := range a.Manifest.Package.Artifacts {
			if artifact.Path == name && artifact.Role == containerImageRole {
				return true
			}
		}
	}
	return false
}

func validateContainerFile(a Artifact, f File) error {
	if f.Role != containerImageRole || f.Text || f.Editable || f.Bytes <= 0 || f.Bytes > maxContainerImageBytes || !hashPattern.MatchString(f.SHA256) || !containerFileAllowed(a, f.Path) {
		return fmt.Errorf("invalid container image source index: %s", f.Path)
	}
	// Imported signed metadata must match the exact manifest, not just its role.
	if a.BuildSpec == nil && a.Manifest.Package != nil {
		for _, artifact := range a.Manifest.Package.Artifacts {
			if artifact.Path == f.Path && artifact.Role == containerImageRole && (artifact.Size != f.Bytes || artifact.SHA256 != f.SHA256) {
				return fmt.Errorf("container image differs from signed manifest: %s", f.Path)
			}
		}
	}
	return nil
}

// streamRegular never allocates in proportion to file size. It checks both the
// opened identity and final size, even when the caller only needs a digest.
func streamRegular(ctx context.Context, name string, maximum int64, out io.Writer) (string, int64, error) {
	if err := checkContext(ctx); err != nil {
		return "", 0, err
	}
	before, err := os.Lstat(name)
	if err != nil {
		return "", 0, err
	}
	if !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > maximum {
		return "", 0, fmt.Errorf("file is not a regular file within package bounds")
	}
	f, err := os.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return "", 0, fmt.Errorf("file changed while opening")
	}
	hash := sha256.New()
	writer := io.Writer(hash)
	if out != nil {
		writer = io.MultiWriter(out, hash)
	}
	n, err := io.CopyBuffer(writer, contextReader{ctx, io.LimitReader(f, maximum+1)}, make([]byte, 64<<10))
	if err != nil {
		return "", n, err
	}
	after, err := f.Stat()
	if err != nil || n != before.Size() || n > maximum || after.Size() != n {
		return "", n, fmt.Errorf("file changed size while streaming")
	}
	return hex.EncodeToString(hash.Sum(nil)), n, checkContext(ctx)
}

func streamCopyRegular(ctx context.Context, source, dest string, maximum int64, expected *File, exclusive bool) (resultErr error) {
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if exclusive {
		flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	out, err := os.OpenFile(dest, flags, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if out != nil {
			resultErr = errors.Join(resultErr, out.Close())
		}
		if resultErr != nil {
			resultErr = errors.Join(resultErr, os.Remove(dest))
		}
	}()
	digest, size, err := streamRegular(ctx, source, maximum, out)
	if err != nil {
		return err
	}
	if expected != nil && (digest != expected.SHA256 || size != expected.Bytes) {
		return fmt.Errorf("container image bytes changed: %s", expected.Path)
	}
	if err = out.Sync(); err != nil {
		return err
	}
	err = out.Close()
	out = nil
	return err
}

func (w *Workspace) containerDirectory() (string, error) {
	if err := realDirectory(w.root); err != nil {
		return "", err
	}
	dir := filepath.Join(w.root, containerImagesDirectory)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if err := realDirectory(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func (w *Workspace) captureContainerImage(ctx context.Context, a Artifact, f File) (_ []byte, resultErr error) {
	if err := validateContainerFile(a, f); err != nil {
		return nil, err
	}
	dir, err := w.containerDirectory()
	if err != nil {
		return nil, err
	}
	release, err := w.sources.LockNamed(ctx, "image-"+f.SHA256)
	if err != nil {
		return nil, err
	}
	defer release()
	dest := filepath.Join(dir, f.SHA256)
	if _, err := os.Lstat(dest); err == nil {
		if err := verifyContainerPath(ctx, filepath.Join(a.TreeDir, filepath.FromSlash(f.Path)), f); err != nil {
			return nil, err
		}
		if err := verifyContainerPath(ctx, dest, f); err != nil {
			return nil, err
		}
		// DropImages looks at the age until the record names the image.
		now := time.Now()
		if err := os.Chtimes(dest, now, now); err != nil {
			return nil, err
		}
		return containerPointer(f), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	temp, err := os.CreateTemp(dir, ".image-")
	if err != nil {
		return nil, err
	}
	name := temp.Name()
	if err := temp.Close(); err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	defer func() {
		if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, fmt.Errorf("remove incomplete image stage: %w", err))
		}
	}()
	if err := streamCopyRegular(ctx, filepath.Join(a.TreeDir, filepath.FromSlash(f.Path)), name, maxContainerImageBytes, &f, false); err != nil {
		return nil, err
	}
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	// The per-digest OS lock covers every publisher. Never replace an existing
	// immutable object: readers may be streaming it in another process.
	if err := os.Rename(name, dest); err != nil {
		return nil, err
	}
	if err := securematerial.SyncDirectory(dir); err != nil {
		return nil, err
	}
	return containerPointer(f), nil
}

func verifyContainerPath(ctx context.Context, name string, f File) error {
	digest, size, err := streamRegular(ctx, name, maxContainerImageBytes, nil)
	if err != nil {
		return err
	}
	if digest != f.SHA256 || size != f.Bytes {
		return fmt.Errorf("container image bytes changed: %s", f.Path)
	}
	return nil
}

func containerSourcePath(ctx context.Context, a Artifact, f File) (string, error) {
	if err := validateContainerFile(a, f); err != nil {
		return "", err
	}
	if a.Source == nil {
		return filepath.Join(a.TreeDir, filepath.FromSlash(f.Path)), nil
	}
	entry, ok := a.sourceFiles[f.Path]
	if !ok || a.sourceStore == nil || a.containerRoot == "" {
		return "", fmt.Errorf("container image source is not attached")
	}
	pointer := containerPointer(f)
	stored, err := a.sourceStore.ReadBlob(ctx, entry.hash, int64(len(pointer)))
	if err != nil {
		return "", fmt.Errorf("read container image pointer: %w", err)
	}
	if string(stored) != string(pointer) {
		return "", fmt.Errorf("container image source pointer mismatch: %s", f.Path)
	}
	if err := realDirectory(filepath.Dir(a.containerRoot)); err != nil {
		return "", err
	}
	if err := realDirectory(a.containerRoot); err != nil {
		return "", err
	}
	return filepath.Join(a.containerRoot, f.SHA256), nil
}
