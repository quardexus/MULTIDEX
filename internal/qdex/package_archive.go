// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package qdex

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

func archiveFiles(reader *zip.Reader) (map[string]*zip.File, error) {
	if reader == nil || len(reader.File) > MaxArchiveEntries {
		return nil, errors.New("archive file count is invalid")
	}
	files, folded, directories := map[string]*zip.File{}, map[string]bool{}, map[string]bool{}
	for _, file := range reader.File {
		name := file.Name
		if file.FileInfo().IsDir() {
			name = strings.TrimSuffix(name, "/")
		}
		if !SafePackagePath(name) || folded[strings.ToLower(name)] || !file.Mode().IsRegular() && !file.FileInfo().IsDir() {
			return nil, fmt.Errorf("unsafe, aliased or duplicate archive path %q", file.Name)
		}
		folded[strings.ToLower(name)] = true
		if file.FileInfo().IsDir() {
			directories[strings.ToLower(name)] = true
		} else {
			files[name] = file
		}
	}
	for name := range files {
		parts := strings.Split(strings.ToLower(name), "/")
		for i := 1; i < len(parts); i++ {
			parent := strings.Join(parts[:i], "/")
			if folded[parent] && !directories[parent] {
				return nil, errors.New("archive file/directory collision")
			}
		}
	}
	return files, nil
}

func ReadPackageManifest(reader *zip.Reader) (*ManifestDocument, error) {
	files, err := archiveFiles(reader)
	if err != nil {
		return nil, err
	}
	file := files["manifest.json"]
	if file == nil || file.UncompressedSize64 > MaxManifestBytes {
		return nil, errors.New("root manifest.json is missing or oversized")
	}
	r, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(r, MaxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	return DecodePackageManifest(raw)
}

// VerifyPackageStructure checks QBOX2 archive layout (manifest ownership, safe
// non-symlink non-aliased entry paths, declared artifact existence & declared
// uncompressed sizes, and absence of undeclared files) without decompressing
// or hashing artifact payloads. Use VerifyPackageArtifacts when byte digests
// or native/container payload headers must also be verified.
func VerifyPackageStructure(reader *zip.Reader, document *ManifestDocument) error {
	actual, err := ReadPackageManifest(reader)
	if err != nil {
		return err
	}
	if document == nil || !bytes.Equal(document.Raw, actual.Raw) {
		return errors.New("manifest does not belong to this archive")
	}
	if actual.FormatVersion == Version {
		return nil
	}
	files, err := archiveFiles(reader)
	if err != nil {
		return err
	}
	declared := map[string]bool{"manifest.json": true, "signature.json": true}
	for _, artifact := range actual.Package.Artifacts {
		file := files[artifact.Path]
		if file == nil || file.UncompressedSize64 != uint64(artifact.Size) {
			return fmt.Errorf("artifact %q missing or size differs", artifact.ID)
		}
		declared[artifact.Path] = true
	}
	for name := range files {
		if !declared[name] {
			return fmt.Errorf("QBOX2 archive contains undeclared file %q", name)
		}
	}
	return nil
}

// VerifyPackageArtifacts validates bytes and target declarations, NOT author
// trust. The existing signature verifier must still authenticate the archive.
func VerifyPackageArtifacts(reader *zip.Reader, document *ManifestDocument) error {
	return VerifyPackageArtifactsContext(context.Background(), reader, document)
}

func VerifyPackageArtifactsContext(ctx context.Context, reader *zip.Reader, document *ManifestDocument) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	actual, err := ReadPackageManifest(reader)
	if err != nil {
		return err
	}
	if document == nil || !bytes.Equal(document.Raw, actual.Raw) {
		return errors.New("manifest does not belong to this archive")
	}
	if actual.FormatVersion == Version {
		return nil
	}
	files, err := archiveFiles(reader)
	if err != nil {
		return err
	}
	declared := map[string]bool{"manifest.json": true, "signature.json": true}
	for _, artifact := range actual.Package.Artifacts {
		if err := ctx.Err(); err != nil {
			return err
		}
		file := files[artifact.Path]
		if file == nil || file.UncompressedSize64 != uint64(artifact.Size) {
			return fmt.Errorf("artifact %q missing or size differs", artifact.ID)
		}
		declared[artifact.Path] = true
		r, err := file.Open()
		if err != nil {
			return err
		}
		hash := sha256.New()
		count, readErr := copyContext(ctx, hash, io.LimitReader(r, artifact.Size+1))
		closeErr := r.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if count != artifact.Size || hex.EncodeToString(hash.Sum(nil)) != artifact.SHA256 {
			return fmt.Errorf("artifact %q digest differs", artifact.ID)
		}
		if artifact.Role == "executable" || artifact.Role == "library" {
			proven, err := archiveNativeTargets(file)
			if err != nil {
				return fmt.Errorf("artifact %q native header: %w", artifact.ID, err)
			}
			for _, target := range artifact.Targets {
				if !containsString(proven, target) {
					return fmt.Errorf("artifact %q does not prove target %q", artifact.ID, target)
				}
			}
		}
		if artifact.Role == "container-image" {
			imageID := ""
			for _, launch := range actual.Package.Launches {
				if launch.Container != nil && launch.Container.ImageArtifact == artifact.ID {
					imageID = launch.Container.ImageID
				}
			}
			r, err := file.Open()
			if err != nil {
				return err
			}
			err = VerifyContainerArchive(ctx, r, imageID, artifact.Targets[0])
			closeErr := r.Close()
			if err != nil {
				return fmt.Errorf("container image %q: %w", artifact.ID, err)
			}
			if closeErr != nil {
				return closeErr
			}
		}
	}
	for name := range files {
		if !declared[name] {
			return fmt.Errorf("QBOX2 archive contains undeclared file %q", name)
		}
	}
	return nil
}

func copyContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buffer := make([]byte, 64<<10)
	var count int64
	for {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		n, err := src.Read(buffer)
		if n > 0 {
			written, writeErr := dst.Write(buffer[:n])
			count += int64(written)
			if writeErr != nil {
				return count, writeErr
			}
			if written != n {
				return count, io.ErrShortWrite
			}
		}
		if err == io.EOF {
			return count, nil
		}
		if err != nil {
			return count, err
		}
	}
}
