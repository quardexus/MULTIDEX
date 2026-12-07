// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"path/filepath"

	"github.com/quardexus/multidex/internal/installer"
)

// An install error is ordinarily uncertain once lifecycle mutation began.
// This narrow proof recognizes a rejected first rename only after all rollback
// work succeeded, with the same signed inactive web app still at the old path.
// Frame tokens deliberately remain revoked; restoring stale authority is unsafe.
type installFailureSettlement struct {
	eligible              bool
	pendingCleanup        bool
	rollbackClean         bool
	transactionRolledBack bool
	previousRevision      [sha256.Size]byte
	backupRejected        *installer.BackupRejectedError
}

func (p *installFailureSettlement) capturePrevious(s *Server, name string, manifest *installer.Manifest) {
	if manifest == nil || !manifest.Frontend || manifest.Index == "" ||
		manifest.Runtime.Mode != "web" || manifest.Command != "" || len(manifest.Executable) != 0 || manifest.Console != nil {
		return
	}
	path := filepath.Join(s.installedAppsDir(), name)
	identity, err := installer.VerifyInstalledIdentity(path)
	if err != nil || !identity.Valid {
		return
	}
	revision, err := installer.InstalledSignatureDigest(path)
	if err != nil {
		return
	}
	p.previousRevision, p.eligible = revision, true
}

func (p *installFailureSettlement) confirmed(s *Server, name string) bool {
	if !p.eligible || p.pendingCleanup || !p.rollbackClean || !p.transactionRolledBack ||
		p.backupRejected == nil || !p.backupRejected.PreviousInstallationUnchanged() {
		return false
	}
	path := filepath.Join(s.installedAppsDir(), name)
	revision, err := installer.InstalledSignatureDigest(path)
	if err != nil || revision != p.previousRevision {
		return false
	}
	identity, err := installer.VerifyInstalledIdentity(path)
	if err != nil || !identity.Valid {
		return false
	}
	// Verification opens/closes handles; a peer must not have replaced the
	// directory or signature during that read either.
	revision, err = installer.InstalledSignatureDigest(path)
	return err == nil && revision == p.previousRevision && p.backupRejected.PreviousInstallationUnchanged()
}
