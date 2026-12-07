// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/selfupdate"
)

const (
	portableLegacyMigrationSchema   = 1
	portableLegacyMigrationMaxBytes = int64(4096)
	portableLegacyMigrationJournal  = "portable-legacy-migration.pending.json"
	portableLegacyMigrationAdopted  = "portable-legacy-migration.adopted.json"
)

type portableLegacyMigrationRecord struct {
	Schema     int    `json:"schema"`
	HealthPath string `json:"health_path,omitempty"`
}

type portableLegacyMigrationAuthority struct {
	target      string
	journalPath string
	adoptedPath string
	healthPath  string
	legacy      bool
}

func preparePortableLegacyMigrationAuthority(
	layout portableRuntimeLayout,
	target, updateHealthPath string,
) (*portableLegacyMigrationAuthority, error) {
	installationSecurity, err := securematerial.PortableInstallationDir(layout.Security)
	if err != nil {
		return nil, err
	}
	authority := &portableLegacyMigrationAuthority{
		target:      filepath.Clean(target),
		journalPath: filepath.Join(installationSecurity, portableLegacyMigrationJournal),
		adoptedPath: filepath.Join(installationSecurity, portableLegacyMigrationAdopted),
	}

	adopted, err := readPortableLegacyMigrationRecord(authority.adoptedPath)
	if err != nil {
		return nil, fmt.Errorf("read portable migration adoption: %w", err)
	}
	if adopted != nil {
		if adopted.Schema != portableLegacyMigrationSchema || adopted.HealthPath != "" {
			return nil, errors.New("portable migration adoption marker is invalid")
		}
		return authority, nil
	}

	journal, err := readPortableLegacyMigrationRecord(authority.journalPath)
	if err != nil {
		return nil, fmt.Errorf("read portable migration journal: %w", err)
	}
	if journal != nil {
		if err := authority.validateJournal(journal); err != nil {
			return nil, err
		}
		if acceptedUpdateHealth(journal.HealthPath) {
			if err := authority.markAdopted(); err != nil {
				return nil, err
			}
			return authority, nil
		}
	}

	authority.legacy = true
	if strings.TrimSpace(updateHealthPath) == "" {
		return authority, nil
	}
	updateHealthPath = filepath.Clean(updateHealthPath)
	if err := validatePortableMigrationHealthPath(authority.target, updateHealthPath); err != nil {
		return nil, err
	}
	authority.healthPath = updateHealthPath
	if err := writePortableLegacyMigrationRecord(authority.journalPath, portableLegacyMigrationRecord{
		Schema:     portableLegacyMigrationSchema,
		HealthPath: updateHealthPath,
	}); err != nil {
		return nil, fmt.Errorf("persist portable migration journal: %w", err)
	}
	return authority, nil
}

func (authority *portableLegacyMigrationAuthority) LegacySourcesAuthoritative() bool {
	return authority != nil && authority.legacy
}

func (authority *portableLegacyMigrationAuthority) MarkDirectLaunchAdopted() error {
	if authority == nil || !authority.legacy || authority.healthPath != "" {
		return nil
	}
	return authority.markAdopted()
}

func (authority *portableLegacyMigrationAuthority) MarkAcceptedUpdateAdopted() error {
	if authority == nil || !authority.legacy || authority.healthPath == "" {
		return nil
	}
	journal, err := readPortableLegacyMigrationRecord(authority.journalPath)
	if err != nil {
		return err
	}
	if journal == nil || journal.Schema != portableLegacyMigrationSchema ||
		!portableMigrationPathsEqual(journal.HealthPath, authority.healthPath) {
		return errors.New("portable migration journal does not identify this update")
	}
	if !acceptedUpdateHealth(authority.healthPath) {
		return errors.New("portable migration update has not been accepted")
	}
	return authority.markAdopted()
}

func (authority *portableLegacyMigrationAuthority) markAdopted() error {
	if err := writePortableLegacyMigrationRecord(authority.adoptedPath, portableLegacyMigrationRecord{
		Schema: portableLegacyMigrationSchema,
	}); err != nil {
		return fmt.Errorf("persist portable migration adoption: %w", err)
	}
	if err := os.Remove(authority.journalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove completed portable migration journal: %w", err)
	}
	if err := securematerial.SyncDirectory(filepath.Dir(authority.journalPath)); err != nil {
		return fmt.Errorf("sync portable migration adoption: %w", err)
	}
	authority.legacy = false
	return nil
}

func (authority *portableLegacyMigrationAuthority) validateJournal(record *portableLegacyMigrationRecord) error {
	if record.Schema != portableLegacyMigrationSchema || strings.TrimSpace(record.HealthPath) == "" {
		return errors.New("portable migration journal is invalid")
	}
	record.HealthPath = filepath.Clean(record.HealthPath)
	return validatePortableMigrationHealthPath(authority.target, record.HealthPath)
}

func validatePortableMigrationHealthPath(target, healthPath string) error {
	if err := validateHostUpdateHealthPath(target, healthPath); err != nil {
		return fmt.Errorf("portable migration health path is invalid: %w", err)
	}
	return nil
}

func acceptedUpdateHealth(healthPath string) bool {
	raw, err := os.ReadFile(selfupdate.HealthAcceptedPath(healthPath))
	return err == nil && string(raw) == "accepted\n"
}

func readPortableLegacyMigrationRecord(path string) (*portableLegacyMigrationRecord, error) {
	raw, err := securematerial.ReadBounded(path, portableLegacyMigrationMaxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record portableLegacyMigrationRecord
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("portable migration marker must contain one object")
	}
	return &record, nil
}

func writePortableLegacyMigrationRecord(path string, record portableLegacyMigrationRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(path, raw, portableLegacyMigrationMaxBytes)
}

func portableMigrationPathsEqual(left, right string) bool {
	return securematerial.PathsEqual(filepath.Clean(left), filepath.Clean(right))
}
