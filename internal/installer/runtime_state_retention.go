// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
)

// CheckRuntimeStateRetention prevents an explicit history activation from
// discarding state introduced by a newer installed version. The caller must
// quiesce the previous process before this check and keep it stopped through
// Activate. Missing old-only files are harmless; present files need a target
// declaration so the ordinary signed state-copy path can retain them.
func (tx *InstallTransaction) CheckRuntimeStateRetention() error {
	if tx == nil || tx.Result == nil || tx.modulesRoot == nil || tx.stagedRoot == nil || tx.finished || tx.activated {
		return errors.New("runtime state retention requires a staged transaction")
	}
	sourceRoot, err := openPinnedChildRoot(tx.modulesRoot, tx.Result.Manifest.Name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open current runtime state: %w", err)
	}
	defer sourceRoot.Close()
	return tx.checkRuntimeStateRetentionRoot(sourceRoot, nil)
}

// PrepareArchivedRuntimeState permits repair of damaged supplier payload only
// when the host supplies the prior protected author and signature revision.
// The signed manifest remains mandatory. State still uses the same exact
// target paths, publisher boundary, collision checks and stable copy as an
// ordinary install; only unrelated damaged payload files may be replaced.
// The caller must keep the prior process stopped until Activate completes.
func (tx *InstallTransaction) PrepareArchivedRuntimeState(expectedAuthorKey string, expectedRevision [sha256.Size]byte) error {
	if tx == nil || tx.Result == nil || tx.modulesRoot == nil || tx.stagedRoot == nil || tx.finished || tx.activated || tx.runtimeStatePrepared {
		return errors.New("archive runtime state repair requires a staged transaction")
	}
	if strings.TrimSpace(expectedAuthorKey) == "" || expectedRevision == ([sha256.Size]byte{}) {
		return errors.New("archive runtime state repair requires a protected source identity and revision")
	}
	sourceRoot, err := openPinnedChildRoot(tx.modulesRoot, tx.Result.Manifest.Name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open protected runtime state source: %w", err)
	}
	defer sourceRoot.Close()
	expected := &installedFileExpectation{authorKey: expectedAuthorKey, signatureDigest: expectedRevision}
	if err := tx.checkRuntimeStateRetentionRoot(sourceRoot, expected); err != nil {
		return err
	}
	stagedIdentity, err := verifyInstalledIdentityRoot(tx.stagedRoot, tx.Result.Manifest.Name)
	if err != nil || !stagedIdentity.Valid {
		if err != nil {
			return fmt.Errorf("verify archive repair destination: %w", err)
		}
		return fmt.Errorf("archive repair destination is not validly signed: %s", stagedIdentity.Reason)
	}
	if len(tx.Result.Manifest.Runtime.StateFiles) != 0 && stagedIdentity.AuthorKey != expectedAuthorKey &&
		!tx.continuityAllows(expectedAuthorKey, stagedIdentity.AuthorKey) {
		return errors.New("runtime state cannot cross package publisher identities")
	}
	if err := tx.copyRuntimeStateFromRoot(sourceRoot, tx.Result.Manifest.Runtime.StateFiles); err != nil {
		return err
	}
	tx.runtimeStatePrepared = true
	return nil
}

func (tx *InstallTransaction) checkRuntimeStateRetentionRoot(sourceRoot *os.Root, expected *installedFileExpectation) error {
	// Only the signed declaration is needed here. A damaged executable or
	// frontend file must not prevent restoration from a healthy archive.
	raw, err := readVerifiedInstalledFileRoot(sourceRoot, "manifest.json", MaxManifestBytes, expected)
	if err != nil {
		return fmt.Errorf("cannot verify current runtime state declaration: %w", err)
	}
	manifest, err := decodeManifestStrict(raw)
	if err != nil {
		return err
	}
	if manifest.Name != tx.Result.Manifest.Name {
		return errors.New("current runtime state declaration belongs to another app")
	}
	accepted := make(map[string]bool, len(tx.Result.Manifest.Runtime.StateFiles))
	for _, name := range tx.Result.Manifest.Runtime.StateFiles {
		accepted[name] = true
	}
	for _, name := range manifest.Runtime.StateFiles {
		if accepted[name] {
			continue
		}
		file, _, err := openRuntimeStateSource(sourceRoot, name)
		if err != nil {
			return fmt.Errorf("cannot verify retained runtime state %q: %w", name, err)
		}
		if file != nil {
			_ = file.Close()
			return fmt.Errorf("cannot activate v%s: it does not declare existing runtime state %q; use a compatible package that preserves this file", tx.Result.Manifest.Version, name)
		}
	}
	return nil
}
