// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/quardexus/multidex/internal/installer"
)

// restoreInterruptedInstall brings back an app whose install stopped between
// moving the previous version aside and activating the new one. Only the exact
// package of the protected activation receipt returns.
func (s *Server) restoreInterruptedInstall(alias string) error {
	if s.moduleLineages == nil || !validModuleAlias(alias) {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(s.installedAppsDir(), alias)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	receipt, ok := s.moduleLineages.entry(alias)
	revision, err := base64.RawURLEncoding.DecodeString(receipt.Revision)
	if !ok || receipt.Tombstoned || receipt.AuthorKey == "" || err != nil || len(revision) != sha256.Size {
		return nil
	}
	if pending, err := protectedModuleRemovalPending(s.securityDir, alias); err != nil || pending {
		return err
	}
	restored, err := installer.RestoreInterruptedInstall(s.installedAppsDir(), alias, receipt.AuthorKey, [sha256.Size]byte(revision))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restore %q after an interrupted install: %w", alias, err)
	}
	if restored {
		log.Printf("Restored %q v%s after an interrupted install", alias, receipt.Version)
	}
	return nil
}
