// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	legacyMigrationMaxEntries = 100000
	legacyMigrationMaxBytes   = int64(8 << 30)
	legacyMigrationMarker     = ".legacy-appdata-imported"
	// Provider-only authority marker: when present with the exact value below,
	// legacy AppData provider secrets are not imported over explicit provisioning.
	providerAuthorityMarker = "agent-providers.authoritative"
	providerAuthorityValue  = "multidex-provider-store-authority-v1\n"
)

// ImportLegacyStore copies the authority owned by this installation from the
// old per-user root into the portable root. It deliberately does not delete the
// old root: root-level author/provider files may still be shared by another old
// Multidex installation. Once RootDirectoryEnv is set, the current process only
// reads and writes the portable destination.
func ImportLegacyStore(
	legacyRoot, portableRoot, installationDirectory string,
	legacySourceAuthoritative bool,
) error {
	legacyRoot, err := cleanAbsoluteDirectory(legacyRoot, "legacy security root")
	if err != nil {
		return err
	}
	portableRoot, err = cleanAbsoluteDirectory(portableRoot, "portable security root")
	if err != nil {
		return err
	}
	if PathsEqual(legacyRoot, portableRoot) {
		return nil
	}
	if err := os.MkdirAll(portableRoot, 0o700); err != nil {
		return fmt.Errorf("create portable security root: %w", err)
	}
	markerPath := filepath.Join(portableRoot, legacyMigrationMarker)
	if marker, markerErr := ReadBounded(markerPath, 128); !legacySourceAuthoritative &&
		markerErr == nil && string(marker) == "multidex-security-import-v1\n" {
		return nil
	} else if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return fmt.Errorf("read legacy security import marker: %w", markerErr)
	}

	budget := &legacyMigrationBudget{}
	entries, err := os.ReadDir(legacyRoot)
	if errors.Is(err, os.ErrNotExist) {
		return AtomicWrite(markerPath, []byte("multidex-security-import-v1\n"), 128)
	}
	if err != nil {
		return fmt.Errorf("read legacy security root: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if entry.Name() == legacyMigrationMarker || entry.Name() == providerAuthorityMarker {
			continue
		}
		if entry.Name() == "agent-providers.json" {
			providerSourceAuthoritative := legacySourceAuthoritative
			if providerSourceAuthoritative {
				marker, markerErr := ReadBounded(filepath.Join(portableRoot, providerAuthorityMarker), 128)
				if markerErr == nil {
					if string(marker) != providerAuthorityValue {
						return errors.New("invalid provider authority marker")
					}
					// Explicit provisioning owns only the provider store. A missing
					// destination still receives the normal protected legacy import.
					providerSourceAuthoritative = false
				} else if !errors.Is(markerErr, os.ErrNotExist) {
					return fmt.Errorf("read provider authority marker: %w", markerErr)
				}
			}
			if err := importLegacyProtectedFile(
				filepath.Join(legacyRoot, entry.Name()),
				filepath.Join(portableRoot, entry.Name()),
				budget,
				providerSourceAuthoritative,
			); err != nil {
				return err
			}
			continue
		}
		if err := importLegacyEntry(
			filepath.Join(legacyRoot, entry.Name()),
			filepath.Join(portableRoot, entry.Name()),
			budget,
			legacySourceAuthoritative,
		); err != nil {
			return err
		}
	}

	legacyInstall, err := InstallationDir(legacyRoot, installationDirectory)
	if err != nil {
		return err
	}
	portableInstall, err := PortableInstallationDir(portableRoot)
	if err != nil {
		return err
	}
	if err := importLegacyTree(
		legacyInstall,
		portableInstall,
		budget,
		legacySourceAuthoritative,
	); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("import installation security state: %w", err)
	}
	return AtomicWrite(markerPath, []byte("multidex-security-import-v1\n"), 128)
}

func importLegacyProtectedFile(
	source, destination string,
	budget *legacyMigrationBudget,
	overwrite bool,
) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("legacy security entry %q is not an ordinary file", source)
	}
	budget.entries++
	budget.bytes += info.Size()
	if budget.entries > legacyMigrationMaxEntries || info.Size() < 0 || budget.bytes > legacyMigrationMaxBytes || info.Size() > 2<<20 {
		return errors.New("legacy provider state exceeds the bounded migration budget")
	}
	if destinationInfo, destinationErr := os.Lstat(destination); destinationErr == nil {
		if !destinationInfo.Mode().IsRegular() || destinationInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("portable security destination %q is not an ordinary file", destination)
		}
		if !overwrite {
			return nil
		}
	} else if !errors.Is(destinationErr, os.ErrNotExist) {
		return destinationErr
	}
	raw, err := readStableLegacyFile(source, info, 2<<20)
	if err != nil {
		return err
	}
	stable, err := readStableLegacyFile(source, info, 2<<20)
	if err != nil || !bytes.Equal(raw, stable) {
		return errors.New("legacy provider state changed during import")
	}
	return Write(destination, raw, 4<<20)
}

type legacyMigrationBudget struct {
	entries int
	bytes   int64
}

func cleanAbsoluteDirectory(path, label string) (string, error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s must be non-empty and absolute", label)
	}
	return filepath.Clean(path), nil
}

func importLegacyTree(
	source, destination string,
	budget *legacyMigrationBudget,
	overwrite bool,
) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("legacy security tree %q is not an ordinary directory", source)
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		sourcePath := filepath.Join(source, entry.Name())
		destinationPath := filepath.Join(destination, entry.Name())
		entryInfo, err := os.Lstat(sourcePath)
		if err != nil {
			return err
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("legacy security entry %q is a symbolic link", sourcePath)
		}
		if entryInfo.IsDir() {
			if err := importLegacyTree(sourcePath, destinationPath, budget, overwrite); err != nil {
				return err
			}
			continue
		}
		if err := importLegacyEntry(sourcePath, destinationPath, budget, overwrite); err != nil {
			return err
		}
	}
	return nil
}

func importLegacyEntry(
	source, destination string,
	budget *legacyMigrationBudget,
	overwrite bool,
) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("legacy security entry %q is not an ordinary file", source)
	}
	budget.entries++
	budget.bytes += info.Size()
	if budget.entries > legacyMigrationMaxEntries || info.Size() < 0 || budget.bytes > legacyMigrationMaxBytes {
		return errors.New("legacy security state exceeds the bounded migration budget")
	}
	if destinationInfo, destinationErr := os.Lstat(destination); destinationErr == nil {
		if !destinationInfo.Mode().IsRegular() || destinationInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("portable security destination %q is not an ordinary file", destination)
		}
		if !overwrite {
			// Exact updater acceptance makes the portable copy authoritative.
			// Later AppData changes are inert compatibility state.
			return nil
		}
	} else if !errors.Is(destinationErr, os.ErrNotExist) {
		return destinationErr
	}

	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	temporary, err := os.CreateTemp(filepath.Dir(destination), ".legacy-import-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	opened, err := input.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() != info.Size() ||
		opened.Mode() != info.Mode() || !opened.ModTime().Equal(info.ModTime()) {
		input.Close()
		temporary.Close()
		return errors.New("legacy security file changed before import")
	}
	hash := sha256.New()
	written, copyErr := io.CopyN(io.MultiWriter(temporary, hash), input, info.Size()+1)
	if copyErr != nil && !errors.Is(copyErr, io.EOF) {
		temporary.Close()
		return copyErr
	}
	if written != info.Size() {
		temporary.Close()
		return errors.New("legacy security file changed during import")
	}
	after, err := input.Stat()
	if err != nil || !os.SameFile(info, after) || after.Size() != info.Size() ||
		after.Mode() != info.Mode() || !after.ModTime().Equal(info.ModTime()) {
		temporary.Close()
		return errors.New("legacy security file changed during import")
	}
	finalHash, err := stableLegacyFileHash(source, info)
	if err != nil || !bytes.Equal(finalHash, hash.Sum(nil)) {
		temporary.Close()
		return errors.New("legacy security file content changed during import")
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := replace(temporaryPath, destination); err != nil {
		return err
	}
	committed = true
	return syncParentDirectory(filepath.Dir(destination))
}

func readStableLegacyFile(path string, expected os.FileInfo, maxBytes int64) ([]byte, error) {
	if expected.Size() < 0 || expected.Size() > maxBytes {
		return nil, fmt.Errorf("legacy security file exceeds %d bytes", maxBytes)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(expected, opened) || opened.Size() != expected.Size() ||
		opened.Mode() != expected.Mode() || !opened.ModTime().Equal(expected.ModTime()) {
		return nil, errors.New("legacy security file changed before import")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != expected.Size() {
		return nil, errors.New("legacy security file changed during import")
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(expected, after) || after.Size() != expected.Size() ||
		after.Mode() != expected.Mode() || !after.ModTime().Equal(expected.ModTime()) {
		return nil, errors.New("legacy security file changed during import")
	}
	return raw, nil
}

func stableLegacyFileHash(path string, expected os.FileInfo) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(expected, opened) || opened.Size() != expected.Size() ||
		opened.Mode() != expected.Mode() || !opened.ModTime().Equal(expected.ModTime()) {
		return nil, errors.New("legacy security file changed before hashing")
	}
	hash := sha256.New()
	written, err := io.Copy(hash, io.LimitReader(file, expected.Size()+1))
	if err != nil || written != expected.Size() {
		return nil, errors.New("legacy security file changed while hashing")
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(expected, after) || after.Size() != expected.Size() ||
		after.Mode() != expected.Mode() || !after.ModTime().Equal(expected.ModTime()) {
		return nil, errors.New("legacy security file changed while hashing")
	}
	return hash.Sum(nil), nil
}
