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

	"github.com/quardexus/multidex/internal/installer"
)

// restoreInterruptedInstalls repairs what the last run was cut off from.
func (s *Server) restoreInterruptedInstalls() {
	names, err := installer.InterruptedInstalls(s.installedAppsDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("Warning: could not look for interrupted installs: %v", err)
	}
	for _, name := range names {
		if err := s.restoreInterruptedInstall(name); err != nil {
			log.Printf("Warning: could not %v", err)
		}
	}
}

// restoreInterruptedInstall brings back an app whose install stopped between
// moving the previous version aside and recording the new one. Only the exact
// package of the protected activation receipt returns.
func (s *Server) restoreInterruptedInstall(alias string) error {
	if s.moduleLineages == nil || !validModuleAlias(alias) {
		return nil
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
