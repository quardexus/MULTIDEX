// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package installer

import (
	"archive/zip"
	"context"
	"errors"
	"github.com/quardexus/multidex/internal/qdex"
	"io"
	"strings"
)

// VerifyPackageContract validates archive structure and v2 artifact bytes
// without choosing a host target, resolving a runtime or executing anything.
// Builders can seal a foreign-target archive; installation separately admits
// the local target and independently verifies publisher authorization.
func VerifyPackageContract(ctx context.Context, path string) (*Manifest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := preflightZipCentralDirectory(path); err != nil {
		return nil, err
	}
	archive, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	if err := validateArchiveExpansion(archive.File); err != nil {
		return nil, err
	}
	manifest, err := readManifest(archive)
	if err != nil {
		return nil, err
	}
	if manifest.FormatVersion != qdex.Version2 {
		return manifest, nil
	}
	document, err := qdex.ReadPackageManifest(&archive.Reader)
	if err != nil {
		return nil, err
	}
	if err := qdex.VerifyPackageArtifactsContext(ctx, &archive.Reader, document); err != nil {
		return nil, err
	}
	return manifest, nil
}

// CheckLegacyNativeTarget refuses a positively identified wrong machine type
// before replacing a running legacy package. Unknown scripts/old headers keep
// their legacy admission behavior, without being labelled verified support.
func CheckLegacyNativeTarget(ctx context.Context, path, target string) error {
	if !qdex.ValidTarget(target) {
		return &AdmissionError{Code: "target_mismatch", Detail: "invalid host target"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := preflightZipCentralDirectory(path); err != nil {
		return err
	}
	r, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer r.Close()
	manifest, err := readManifest(r)
	if err != nil {
		return err
	}
	if manifest.FormatVersion == qdex.Version2 {
		return nil
	}
	executable := manifest.Executable[strings.SplitN(target, "-", 2)[0]]
	if executable == "" {
		return nil
	}
	for _, file := range r.File {
		if file.Name == executable {
			reader, err := file.Open()
			if err != nil {
				return err
			}
			header, readErr := io.ReadAll(io.LimitReader(reader, 1<<20))
			closeErr := reader.Close()
			if readErr != nil {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			proven, err := qdex.NativeTargets(header)
			if errors.Is(err, qdex.ErrUnknownArchitecture) {
				return nil
			}
			if err != nil {
				return err
			}
			for _, actual := range proven {
				if actual == target {
					return nil
				}
			}
			return &AdmissionError{Code: "target_mismatch", Detail: "legacy native executable has a different OS or CPU architecture"}
		}
	}
	return &AdmissionError{Code: "native_executable_missing", Detail: "legacy executable is missing from the archive"}
}
