// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package installer

import "context"

// PackageExtraction is a verified, temporary payload for source inspection.
// It deliberately exposes no activation, command execution or runtime admission.
type PackageExtraction struct {
	Manifest    Manifest
	Directory   string
	transaction *InstallTransaction
}

func (e *PackageExtraction) Close() error {
	if e == nil || e.transaction == nil {
		return nil
	}
	return e.transaction.Rollback()
}

// ExtractVerifiedPackage preserves all signed payload bytes, including native
// artifacts for foreign targets, without preparing or running their runtimes.
func ExtractVerifiedPackage(ctx context.Context, packagePath, privateRoot string, expected SigResult, expectedSHA256 string) (*PackageExtraction, error) {
	options := frozenInstallOptions(InstallOptions{Context: ctx})
	tx, err := stagePackageVerified(packagePath, privateRoot, expected, expectedSHA256, &options, true)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return &PackageExtraction{Manifest: tx.Result.Manifest, Directory: tx.Result.InstallDir, transaction: tx}, nil
}
