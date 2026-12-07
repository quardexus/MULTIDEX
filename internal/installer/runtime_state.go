// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxRuntimeStateFileBytes  int64 = 8 << 30
	maxRuntimeStateTotalBytes int64 = 16 << 30
)

type runtimeStateSnapshotFile struct {
	name   string
	source *os.File
	before os.FileInfo
	digest []byte
}

func archivePathIndex(files []*zip.File) map[string]string {
	index := make(map[string]string, len(files))
	for _, file := range files {
		name := strings.ReplaceAll(file.Name, "\\", "/")
		name = strings.TrimSuffix(name, "/")
		if name == "" {
			continue
		}
		index[signedPathCollisionKey(name)] = name
	}
	return index
}

// preserveDeclaredRuntimeState copies only the exact paths authorized by the
// new signed manifest. Requiring a valid previous package from the same author
// prevents an unrelated publisher (or an unsigned package) from inheriting
// mutable files under a reused alias.
func (tx *InstallTransaction) preserveDeclaredRuntimeState() (err error) {
	stateFiles := tx.Result.Manifest.Runtime.StateFiles
	if len(stateFiles) == 0 {
		return nil
	}

	if tx.stagedRoot == nil || tx.modulesRoot == nil {
		return errors.New("runtime state rooted transaction handles are not available")
	}
	sourceRoot, err := openPinnedChildRoot(tx.modulesRoot, tx.Result.Manifest.Name)
	if err != nil {
		return fmt.Errorf("open pinned runtime state source: %w", err)
	}
	defer sourceRoot.Close()
	return tx.preserveRuntimeStateFromRoot(sourceRoot, stateFiles, nil)
}

// PreserveRuntimeStateFrom copies an explicitly bounded compatibility state
// set from a separately rooted, already-installed package into the private
// staging tree. The source package and signature revision must match the
// protected identity admitted by the caller. This is intentionally narrower
// than a filesystem copy: paths receive the same non-executable validation,
// collision checks, size limits, and whole-set stability checks as signed
// runtime.state_files.
func (tx *InstallTransaction) PreserveRuntimeStateFrom(sourceDir string, stateFiles []string, expected SigResult, expectedRevision [sha256.Size]byte) error {
	if tx == nil || tx.Result == nil || tx.stagedRoot == nil || tx.modulesRoot == nil || tx.finished || tx.activated {
		return errors.New("install transaction is not privately staged")
	}
	if len(tx.Result.Manifest.Runtime.StateFiles) != 0 {
		return errors.New("compatibility runtime state is only valid before a package declares runtime.state_files")
	}
	policy := tx.Result.Manifest
	policy.Runtime.StateFiles = append([]string(nil), stateFiles...)
	if err := validateRuntimeStateFiles(&policy); err != nil {
		return fmt.Errorf("validate compatibility runtime state policy: %w", err)
	}
	sourceRoot, err := openExistingRootNoFollow(sourceDir)
	if err != nil {
		return fmt.Errorf("open protected runtime state source: %w", err)
	}
	defer sourceRoot.Close()
	expectation := &runtimeStateSourceExpectation{identity: expected, revision: expectedRevision}
	if err := tx.preserveRuntimeStateFromRoot(sourceRoot, policy.Runtime.StateFiles, expectation); err != nil {
		return err
	}
	tx.runtimeStatePrepared = true
	return nil
}

type runtimeStateSourceExpectation struct {
	identity SigResult
	revision [sha256.Size]byte
}

type publisherContinuity struct {
	previousAuthorKey string
	nextAuthorKey     string
}

// AllowPublisherContinuity records the host's decision that the installed
// package's author key and this package's author key belong to one Quardexus
// ID account (both attested, the new one unrevoked). Runtime state then
// crosses between exactly these two keys, as for an update by the same key.
// The installer does not judge attestations itself; the host does, with the
// attestation keys built into Multidex.
func (tx *InstallTransaction) AllowPublisherContinuity(previousAuthorKey, nextAuthorKey string) error {
	if tx == nil || tx.Result == nil || tx.finished || tx.activated {
		return errors.New("install transaction is not privately staged")
	}
	previousAuthorKey, nextAuthorKey = strings.TrimSpace(previousAuthorKey), strings.TrimSpace(nextAuthorKey)
	if previousAuthorKey == "" || nextAuthorKey == "" {
		return errors.New("publisher continuity needs both author keys")
	}
	tx.publisherContinuity = &publisherContinuity{previousAuthorKey: previousAuthorKey, nextAuthorKey: nextAuthorKey}
	return nil
}

func (tx *InstallTransaction) continuityAllows(previousAuthorKey, nextAuthorKey string) bool {
	continuity := tx.publisherContinuity
	return continuity != nil && previousAuthorKey != "" && nextAuthorKey != "" &&
		subtle.ConstantTimeCompare([]byte(continuity.previousAuthorKey), []byte(previousAuthorKey)) == 1 &&
		subtle.ConstantTimeCompare([]byte(continuity.nextAuthorKey), []byte(nextAuthorKey)) == 1
}

func (tx *InstallTransaction) preserveRuntimeStateFromRoot(sourceRoot *os.Root, stateFiles []string, expected *runtimeStateSourceExpectation) (err error) {

	stagedIdentity, identityErr := verifyInstalledIdentityRoot(tx.stagedRoot, tx.Result.Manifest.Name)
	if identityErr != nil || !stagedIdentity.Valid {
		if identityErr != nil {
			return fmt.Errorf("verify runtime-state destination package: %w", identityErr)
		}
		return fmt.Errorf("runtime.state_files requires a valid signed destination package: %s", stagedIdentity.Reason)
	}
	previousIdentity, identityErr := verifyInstalledIdentityRoot(sourceRoot, tx.Result.Manifest.Name)
	if identityErr != nil || !previousIdentity.Valid {
		if identityErr != nil {
			return fmt.Errorf("verify runtime-state source package: %w", identityErr)
		}
		return fmt.Errorf("runtime state source package is not validly signed: %s", previousIdentity.Reason)
	}
	if previousIdentity.AuthorKey != stagedIdentity.AuthorKey && !tx.continuityAllows(previousIdentity.AuthorKey, stagedIdentity.AuthorKey) {
		return fmt.Errorf("runtime state cannot cross package publisher identities")
	}
	if expected != nil {
		if !expected.identity.Present || !expected.identity.Valid ||
			previousIdentity.Fingerprint != expected.identity.Fingerprint ||
			subtle.ConstantTimeCompare([]byte(previousIdentity.AuthorKey), []byte(expected.identity.AuthorKey)) != 1 {
			return fmt.Errorf("runtime state source differs from the protected package identity")
		}
		signatureRaw, readErr := readRootRegularFileBounded(sourceRoot, SignatureName, maxSignatureBytes)
		if readErr != nil {
			return fmt.Errorf("read runtime state source signature: %w", readErr)
		}
		actualRevision := sha256.Sum256(signatureRaw)
		if subtle.ConstantTimeCompare(actualRevision[:], expected.revision[:]) != 1 {
			return fmt.Errorf("runtime state source differs from the protected package revision")
		}
	}
	return tx.copyRuntimeStateFromRoot(sourceRoot, stateFiles)
}

func (tx *InstallTransaction) copyRuntimeStateFromRoot(sourceRoot *os.Root, stateFiles []string) (err error) {
	snapshot := make([]runtimeStateSnapshotFile, 0, len(stateFiles))
	copied := make([]string, 0, len(stateFiles))
	defer func() {
		for i := range snapshot {
			if snapshot[i].source != nil {
				_ = snapshot[i].source.Close()
				snapshot[i].source = nil
			}
		}
		if err == nil {
			return
		}
		for _, target := range copied {
			_ = tx.stagedRoot.RemoveAll(target)
		}
	}()

	var totalBytes int64
	for _, name := range stateFiles {
		if packagePath, exists := tx.packagePaths[signedPathCollisionKey(name)]; exists {
			return fmt.Errorf("runtime state path %q collides with package payload %q", name, packagePath)
		}

		source, info, openErr := openRuntimeStateSource(sourceRoot, name)
		if openErr != nil {
			return fmt.Errorf("open runtime state %q: %w", name, openErr)
		}
		if source == nil {
			snapshot = append(snapshot, runtimeStateSnapshotFile{name: name})
			continue
		}
		snapshot = append(snapshot, runtimeStateSnapshotFile{name: name, source: source, before: info})
		item := &snapshot[len(snapshot)-1]
		if info.Size() > maxRuntimeStateFileBytes {
			return fmt.Errorf("runtime state %q is %d bytes (limit %d)", name, info.Size(), maxRuntimeStateFileBytes)
		}
		if totalBytes > maxRuntimeStateTotalBytes-info.Size() {
			return fmt.Errorf("runtime state exceeds aggregate limit %d", maxRuntimeStateTotalBytes)
		}
		totalBytes += info.Size()

		target := filepath.FromSlash(name)
		if mkdirErr := tx.stagedRoot.MkdirAll(filepath.Dir(target), 0700); mkdirErr != nil {
			return fmt.Errorf("create runtime state directory for %q: %w", name, mkdirErr)
		}
		digest, copyErr := copyRuntimeStateFile(source, info, tx.stagedRoot, target)
		if copyErr != nil {
			return fmt.Errorf("preserve runtime state %q: %w", name, copyErr)
		}
		copied = append(copied, target)
		item.digest = digest
	}

	// Validate the complete declared set only after every file has been copied.
	// Per-file validation would permit a SQLite database and its WAL/SHM files
	// to come from different moments if an external writer changed an earlier
	// sidecar while a later one was being copied.
	if stateErr := verifyRuntimeStateSnapshot(sourceRoot, snapshot); stateErr != nil {
		return stateErr
	}
	for i := range snapshot {
		if snapshot[i].source == nil {
			continue
		}
		if closeErr := snapshot[i].source.Close(); closeErr != nil {
			return fmt.Errorf("close runtime state %q: %w", snapshot[i].name, closeErr)
		}
		snapshot[i].source = nil
	}
	return nil
}

func verifyRuntimeStateSnapshot(root *os.Root, snapshot []runtimeStateSnapshotFile) error {
	for i := range snapshot {
		item := &snapshot[i]
		if item.source == nil {
			if err := verifyRuntimeStateStillAbsent(root, item.name); err != nil {
				return fmt.Errorf("verify absent runtime state %q: %w", item.name, err)
			}
			continue
		}
		if err := verifyRuntimeStateSourceUnchanged(item.source, item.before, item.digest); err != nil {
			return fmt.Errorf("verify runtime state %q: %w", item.name, err)
		}
		if err := verifyRuntimeStatePathIdentity(root, item.name, item.before); err != nil {
			return fmt.Errorf("verify runtime state path %q: %w", item.name, err)
		}
	}
	return nil
}

func openRuntimeStateSource(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	current := ""
	for _, component := range strings.Split(name, "/") {
		if current == "" {
			current = component
		} else {
			current = filepath.Join(current, component)
		}
		info, err := root.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("path contains a symbolic link or reparse point: %s", current)
		}
	}

	file, err := root.Open(filepath.FromSlash(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		_ = file.Close()
		return nil, nil, fmt.Errorf("source is not a regular file")
	}
	return file, info, nil
}

func copyRuntimeStateFile(source *os.File, before os.FileInfo, targetRoot *os.Root, target string) (digest []byte, err error) {
	targetFile, err := targetRoot.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = targetFile.Close()
		}
		if err != nil {
			_ = targetRoot.RemoveAll(target)
		}
	}()

	copiedHash := sha256.New()
	written, err := io.Copy(io.MultiWriter(targetFile, copiedHash), io.LimitReader(source, before.Size()+1))
	if err != nil {
		return nil, err
	}
	if written != before.Size() {
		return nil, fmt.Errorf("source changed size during copy: copied %d of %d bytes", written, before.Size())
	}
	if err := targetFile.Chmod(0600); err != nil {
		return nil, err
	}
	if err := targetFile.Sync(); err != nil {
		return nil, err
	}
	if closeErr := targetFile.Close(); closeErr != nil {
		closed = true
		return nil, closeErr
	}
	closed = true
	return copiedHash.Sum(nil), nil
}

func verifyRuntimeStateStillAbsent(root *os.Root, name string) error {
	_, err := root.Lstat(filepath.FromSlash(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("file appeared while runtime state was copied")
}

func verifyRuntimeStatePathIdentity(root *os.Root, name string, before os.FileInfo) error {
	current := ""
	var after os.FileInfo
	for _, component := range strings.Split(name, "/") {
		if current == "" {
			current = component
		} else {
			current = filepath.Join(current, component)
		}
		info, err := root.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path contains a symbolic link or reparse point: %s", current)
		}
		after = info
	}
	if after == nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return errors.New("source path identity changed while runtime state was copied")
	}
	return nil
}

func verifyRuntimeStateSourceUnchanged(source *os.File, before os.FileInfo, copiedDigest []byte) error {
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind source for stability check: %w", err)
	}
	currentHash := sha256.New()
	read, err := io.Copy(currentHash, io.LimitReader(source, before.Size()+1))
	if err != nil {
		return fmt.Errorf("rehash source for stability check: %w", err)
	}
	after, err := source.Stat()
	if err != nil {
		return fmt.Errorf("restat source for stability check: %w", err)
	}
	if !after.Mode().IsRegular() || read != before.Size() || after.Size() != before.Size() ||
		!after.ModTime().Equal(before.ModTime()) || !bytes.Equal(currentHash.Sum(nil), copiedDigest) {
		return fmt.Errorf("source changed while runtime state was copied")
	}
	return nil
}
