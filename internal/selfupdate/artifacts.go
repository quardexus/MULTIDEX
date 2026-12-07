// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package selfupdate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/quardexus/multidex/internal/portableruntime"
)

const (
	ArtifactUpdate       = "update"
	ArtifactUpdateLock   = "update-lock"
	ArtifactUpdatePlan   = "update-plan"
	ArtifactUpdateHelper = "update-helper"
	ArtifactBackup       = "backup"
	ArtifactHealth       = "health"

	artifactBackupCopy = "backup-copy"
)

// ArtifactDirectory returns the only directory in which this release creates
// transient self-update state. The single exception is the final rollback
// image returned by BackupPath, which temporarily sits beside the live target.
// This function is deliberately pure so untrusted helper plans can be
// validated without creating filesystem entries.
func ArtifactDirectory(target string) (string, error) {
	target, err := canonicalAbsolutePath(target)
	if err != nil {
		return "", fmt.Errorf("resolve update target: %w", err)
	}
	if filepath.Base(target) == "." || filepath.Base(target) == string(filepath.Separator) {
		return "", errors.New("update target has no filename")
	}
	layout, err := portableruntime.Resolve(filepath.Dir(target))
	if err != nil {
		return "", err
	}
	return layout.Update, nil
}

// PrepareArtifactDirectory creates the private update namespace and rejects a
// final component that is not a plain directory. Candidate files are checked
// independently before use; this prevents a file/symlink substitution at the
// namespace boundary from silently widening their accepted location.
func PrepareArtifactDirectory(target string) (string, error) {
	dir, err := ArtifactDirectory(target)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create update artifact directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("inspect update artifact directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isArtifactReparsePoint(info) {
		return "", errors.New("update artifact directory is not a plain directory")
	}
	// Update artifacts include executable and health authority. Protect the
	// namespace root only: new artifacts inherit this boundary, while a
	// recursive ACL walk could touch the running helper/lock on every acquire
	// and turn an SMB update critical path into an unbounded operation.
	if err := portableruntime.ProtectPrivateDirectoryRoot(dir); err != nil {
		return "", fmt.Errorf("protect update artifact directory: %w", err)
	}
	return dir, nil
}

// ExistingArtifactDirectory inspects the portable update namespace without
// creating it. Startup cleanup uses this so an installation that has never
// updated does not gain an empty runtime/update directory merely by launching.
func ExistingArtifactDirectory(target string) (string, bool, error) {
	dir, err := ArtifactDirectory(target)
	if err != nil {
		return "", false, err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return dir, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect update artifact directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isArtifactReparsePoint(info) {
		return "", false, errors.New("update artifact directory is not a plain directory")
	}
	return dir, true, nil
}

// RemoveArtifactDirectoryIfEmpty removes only the exact portable update
// namespace and only when the filesystem proves that it is empty. A non-empty
// directory is a normal concurrent/incomplete transaction and is left alone.
func RemoveArtifactDirectoryIfEmpty(target string) error {
	dir, exists, err := ExistingArtifactDirectory(target)
	if err != nil || !exists {
		return err
	}
	return removeArtifactDirectoryPathIfEmpty(dir)
}

func removeArtifactDirectoryPathIfEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(entries) != 0 {
		return nil
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// BackupPath returns the one update artifact intentionally kept beside the
// live executable. Keeping target and target.old together makes the rollback
// state visible and preserves the existing replacement contract.
func BackupPath(target string) (string, error) {
	target, err := canonicalAbsolutePath(target)
	if err != nil {
		return "", err
	}
	return target + ".old", nil
}

// ValidateArtifactPath accepts the exact adjacent rollback image or canonical
// absolute direct children of the target installation's update directory with
// one bounded generated name.
func ValidateArtifactPath(target, candidate, kind string) error {
	dir, err := ArtifactDirectory(target)
	if err != nil {
		return err
	}
	target, err = canonicalAbsolutePath(target)
	if err != nil {
		return err
	}
	if candidate == "" || !filepath.IsAbs(candidate) || filepath.Clean(candidate) != candidate {
		return fmt.Errorf("%s file path is not canonical and absolute", kind)
	}
	if kind == ArtifactBackup {
		if !pathsEqual(candidate, target+".old") {
			return errors.New("update backup is not beside the live executable")
		}
		return validateArtifactName(filepath.Base(target), filepath.Base(candidate), kind)
	}
	if !pathsEqual(filepath.Dir(candidate), dir) {
		return fmt.Errorf("%s file is outside the portable update directory", kind)
	}

	return validateArtifactName(filepath.Base(target), filepath.Base(candidate), kind)
}

// ValidateLegacyArtifactPath recognizes one-generation target-adjacent
// hand-off files. New code never creates these paths, but a newly installed
// binary must still acknowledge the health/helper contract of the version
// that launched it or that legitimate update would roll back.
func ValidateLegacyArtifactPath(target, candidate, kind string) error {
	target, err := canonicalAbsolutePath(target)
	if err != nil {
		return err
	}
	if candidate == "" || !filepath.IsAbs(candidate) || filepath.Clean(candidate) != candidate {
		return fmt.Errorf("legacy %s file path is not canonical and absolute", kind)
	}
	if !pathsEqual(filepath.Dir(candidate), filepath.Dir(target)) {
		return fmt.Errorf("legacy %s file is outside the installation directory", kind)
	}
	return validateArtifactName(filepath.Base(target), filepath.Base(candidate), kind)
}

func validateArtifactName(base, name, kind string) error {
	switch kind {
	case ArtifactBackup:
		if !pathNamesEqual(name, base+".old") {
			return errors.New("invalid update backup filename")
		}
		return nil
	case ArtifactUpdateLock:
		if !pathNamesEqual(name, "."+base+".update.lock") {
			return errors.New("invalid update lock filename")
		}
		return nil
	}

	prefix := "." + base + "." + kind + "-"
	extension := ""
	switch kind {
	case ArtifactUpdate, artifactBackupCopy:
	case ArtifactHealth:
	case ArtifactUpdateHelper:
		extension = ".exe"
	case ArtifactUpdatePlan:
		extension = ".json"
	default:
		return fmt.Errorf("unknown update artifact kind %q", kind)
	}
	if !hasPathNamePrefix(name, prefix) || (extension != "" && !hasPathNameSuffix(name, extension)) ||
		len(name) <= len(prefix)+len(extension) {
		return fmt.Errorf("invalid %s filename", kind)
	}
	nonce := name[len(prefix) : len(name)-len(extension)]
	if nonce == "" {
		return fmt.Errorf("invalid %s filename", kind)
	}
	for _, character := range nonce {
		if character < '0' || character > '9' {
			return fmt.Errorf("invalid %s filename", kind)
		}
	}
	return nil
}

func canonicalAbsolutePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func pathsEqual(left, right string) bool {
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func pathNamesEqual(left, right string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func hasPathNamePrefix(value, prefix string) bool {
	if runtime.GOOS == "windows" {
		return strings.HasPrefix(strings.ToLower(value), strings.ToLower(prefix))
	}
	return strings.HasPrefix(value, prefix)
}

func hasPathNameSuffix(value, suffix string) bool {
	if runtime.GOOS == "windows" {
		return strings.HasSuffix(strings.ToLower(value), strings.ToLower(suffix))
	}
	return strings.HasSuffix(value, suffix)
}
