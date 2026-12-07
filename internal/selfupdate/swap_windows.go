// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package selfupdate

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

var moveFileExWindows = moveFileExWriteThrough

// Swap replaces target only after the old process has released its image.
// A durable copy preserves rollback first; MoveFileEx then atomically replaces
// the continuously-present target. This avoids ReplaceFileW's documented
// partial-failure states, where the target can disappear even though the call
// reports an error.
func Swap(staged, target, backup string) error {
	defer func() { _ = RemoveArtifactDirectoryIfEmpty(target) }()
	if !sameWindowsVolume(staged, target) || !sameWindowsVolume(backup, target) {
		return errors.New("update files must share one volume")
	}
	for _, path := range []string{staged, target} {
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect update file %s: %w", filepath.Base(path), err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("update file %s is not regular", filepath.Base(path))
		}
	}
	if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale backup: %w", err)
	}

	if err := copyWindowsBackup(target, backup); err != nil {
		return fmt.Errorf("create rollback backup: %w", err)
	}
	if err := moveFileExWithCommittedState(staged, target, "activate staged executable"); err != nil {
		if IsCommittedError(err) {
			return err
		}
		return fmt.Errorf("activate staged executable: %w", err)
	}
	return nil
}

// RollbackFiles preserves a valid target until the atomic replacement of that
// path succeeds; it never opens the remove-then-rename gap used previously.
func RollbackFiles(target, backup string) error {
	if !sameWindowsVolume(target, backup) {
		return errors.New("rollback files must share one volume")
	}
	if err := waitRemovable(target, 15*time.Second); err != nil {
		return err
	}
	if info, err := os.Stat(backup); err != nil {
		return fmt.Errorf("inspect rollback backup: %w", err)
	} else if !info.Mode().IsRegular() {
		return errors.New("rollback backup is not a regular file")
	}
	if err := moveFileExWithCommittedState(backup, target, "restore rollback executable"); err != nil {
		if IsCommittedError(err) {
			return err
		}
		return fmt.Errorf("restore backup: %w", err)
	}
	return nil
}

// moveFileExWithCommittedState distinguishes a pre-commit MoveFileEx failure
// from a late error reported after the source contents became the destination.
// The source handle is opened with delete sharing so it remains readable after
// a successful rename. Hashing is needed only on the rare error path; matching
// exact contents are a safe committed postcondition even on filesystems where
// REPLACE_EXISTING preserves the destination's file identity.
func moveFileExWithCommittedState(from, to, operation string) error {
	source, err := openWindowsMoveSource(from)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := moveFileExWindows(from, to); err != nil {
		// Matching bytes alone are insufficient: a pre-existing destination may
		// already contain the same release. The source pathname must also have
		// disappeared, proving that the rename reached its committed state.
		_, sourceErr := os.Lstat(from)
		if errors.Is(sourceErr, os.ErrNotExist) && windowsMoveContentsMatch(source, to) {
			return &CommittedError{Operation: operation, Err: err}
		}
		return err
	}
	return nil
}

func openWindowsMoveSource(path string) (*os.File, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = windows.CloseHandle(handle)
		return nil, errors.New("open source file handle")
	}
	return file, nil
}

func windowsMoveContentsMatch(source *os.File, destination string) bool {
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return false
	}
	sourceHash := sha256.New()
	if _, err := io.Copy(sourceHash, source); err != nil {
		return false
	}
	target, err := os.Open(destination)
	if err != nil {
		return false
	}
	defer target.Close()
	targetHash := sha256.New()
	if _, err := io.Copy(targetHash, target); err != nil {
		return false
	}
	return bytes.Equal(sourceHash.Sum(nil), targetHash.Sum(nil))
}

func moveFileExWriteThrough(from, to string) error {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(
		fromPtr,
		toPtr,
		windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH,
	)
}

func copyWindowsBackup(source, backup string) (err error) {
	src, err := os.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("current executable is not a regular file")
	}

	// Only the completed target.old rollback image may sit beside the live
	// executable. Build its copy in runtime/update, sync it there, then perform
	// the single durable move to the adjacent final name.
	scratchDir, err := PrepareArtifactDirectory(source)
	if err != nil {
		return err
	}
	defer func() { _ = RemoveArtifactDirectoryIfEmpty(source) }()
	targetBase := strings.TrimSuffix(filepath.Base(backup), ".old")
	tmp, err := os.CreateTemp(scratchDir, "."+targetBase+".backup-copy-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := ValidateArtifactPath(source, tmpPath, artifactBackupCopy); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	closed := false
	defer func() {
		if !closed {
			if closeErr := tmp.Close(); err == nil && closeErr != nil {
				err = closeErr
			}
		}
		_ = os.Remove(tmpPath)
	}()
	if _, err := io.Copy(tmp, src); err != nil {
		return err
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	closed = true
	if err := moveFileExWindows(tmpPath, backup); err != nil {
		return err
	}
	return nil
}

func sameWindowsVolume(a, b string) bool {
	aAbs, errA := filepath.Abs(a)
	bAbs, errB := filepath.Abs(b)
	return errA == nil && errB == nil && strings.EqualFold(
		filepath.VolumeName(filepath.Clean(aAbs)),
		filepath.VolumeName(filepath.Clean(bAbs)),
	)
}

func waitRemovable(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err == nil {
			_ = f.Close()
			return nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for %s to unlock", path)
		}
		time.Sleep(300 * time.Millisecond)
	}
}
