// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package selfupdate

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// UpdateLock is a byte-range lock in the portable update directory. Unlike a
// named mutex it is honored by SMB, so two machines updating the same network
// installation cannot race the shared target and rollback paths.
type UpdateLock struct {
	file       *os.File
	path       string
	overlapped windows.Overlapped
	legacy     *UpdateLock
}

func acquireUpdateLockOnce(path string) (*UpdateLock, error) {
	lock, _, err := acquireWindowsUpdateLock(path, windows.OPEN_ALWAYS)
	return lock, err
}

func acquireExistingUpdateLockOnce(path string) (*UpdateLock, bool, error) {
	return acquireWindowsUpdateLock(path, windows.OPEN_EXISTING)
}

func openExistingUpdateLockHandle(path string) (*UpdateLock, bool, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, false, fmt.Errorf("open update lock: %w", err)
	}
	h, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("open update lock: %w", err)
	}
	return &UpdateLock{file: os.NewFile(uintptr(h), path), path: path}, true, nil
}

func tryAcquireUpdateLockHandle(lock *UpdateLock) error {
	err := windows.LockFileEx(
		windows.Handle(lock.file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &lock.overlapped,
	)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return ErrUpdateInProgress
	}
	if err != nil {
		return fmt.Errorf("lock update installation: %w", err)
	}
	return nil
}

func closeUpdateLockHandle(lock *UpdateLock) error {
	if lock == nil || lock.file == nil {
		return nil
	}
	err := lock.file.Close()
	lock.file = nil
	return err
}

func acquireWindowsUpdateLock(path string, creationDisposition uint32) (*UpdateLock, bool, error) {
	// os.OpenFile shares only read/write; the lock file must also share
	// delete so the releasing holder can unlink it while every other
	// prober still holds (or is opening) a handle.
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, false, fmt.Errorf("open update lock: %w", err)
	}
	h, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		creationDisposition,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if creationDisposition == windows.OPEN_EXISTING &&
		(errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND)) {
		return nil, false, nil
	}
	if err != nil {
		return nil, creationDisposition == windows.OPEN_EXISTING, fmt.Errorf("open update lock: %w", err)
	}
	f := os.NewFile(uintptr(h), path)
	lock := &UpdateLock{file: f, path: path}
	err = tryAcquireUpdateLockHandle(lock)
	if err != nil {
		_ = f.Close()
		return nil, true, err
	}
	return lock, true, nil
}

// release drops the byte-range lock and closes the handle without touching
// the file name.
func (l *UpdateLock) release() error {
	err := windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, &l.overlapped)
	closeErr := l.file.Close()
	l.file = nil
	if err != nil {
		return fmt.Errorf("unlock update installation: %w", err)
	}
	return closeErr
}
