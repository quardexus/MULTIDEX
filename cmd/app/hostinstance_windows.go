// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func samePlatformHostLockIdentity(captured, named os.FileInfo) bool {
	left, leftOK := captured.Sys().(*syscall.Win32FileAttributeData)
	right, rightOK := named.Sys().(*syscall.Win32FileAttributeData)
	if !leftOK || !rightOK {
		return false
	}
	if left.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		right.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	return left.CreationTime == right.CreationTime
}

func retainPlatformHostLockIdentity(path string, captured os.FileInfo) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = windows.CloseHandle(handle)
		return nil, errors.New("wrap retained legacy host lock identity")
	}
	info, err := file.Stat()
	if err != nil || !sameCapturedHostLockFile(captured, info) {
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("retained legacy host lock identity changed")
	}
	return file, nil
}

func removePlatformCapturedHostLock(path string, captured os.FileInfo, _ *os.File) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(
		name,
		windows.GENERIC_READ|windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = windows.CloseHandle(handle)
		return errors.New("wrap deletable legacy host lock handle")
	}
	info, statErr := file.Stat()
	if statErr != nil || !sameCapturedHostLockFile(captured, info) {
		_ = file.Close()
		if statErr != nil {
			return statErr
		}
		return nil
	}
	deleteFile := uint32(1)
	deleteErr := windows.SetFileInformationByHandle(
		handle,
		windows.FileDispositionInfo,
		(*byte)(unsafe.Pointer(&deleteFile)),
		uint32(unsafe.Sizeof(deleteFile)),
	)
	closeErr := file.Close()
	return errors.Join(deleteErr, closeErr)
}

type hostFileLock struct {
	file            *os.File
	overlapped      windows.Overlapped
	legacy          *hostFileLock
	cleanupPath     string
	cleanupIdentity os.FileInfo
	cleanupHandle   *os.File
}

func tryAcquireHostFileLock(path string) (*hostFileLock, error) {
	return acquireHostFileLock(path, windows.OPEN_ALWAYS)
}

func tryAcquireExistingHostFileLock(path string) (*hostFileLock, bool, error) {
	lock, err := acquireHostFileLock(path, windows.OPEN_EXISTING)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if err := captureLegacyHostLockCleanup(lock, path); err != nil {
		_ = lock.Close()
		return nil, true, err
	}
	return lock, true, nil
}

func acquireHostFileLock(path string, creationDisposition uint32) (*hostFileLock, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("open host lock: %w", err)
	}
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		creationDisposition,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, fmt.Errorf("open host lock: %w", err)
	}
	file := os.NewFile(uintptr(handle), path)
	lock := &hostFileLock{file: file}
	err = windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &lock.overlapped,
	)
	if err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, errHostFileLocked
		}
		return nil, fmt.Errorf("lock host installation: %w", err)
	}
	return lock, nil
}

func (lock *hostFileLock) Close() error {
	if lock == nil {
		return nil
	}
	var result error
	if lock.file != nil {
		cleanupPath := lock.cleanupPath
		cleanupIdentity := lock.cleanupIdentity
		cleanupHandle := lock.cleanupHandle
		lock.cleanupPath = ""
		lock.cleanupIdentity = nil
		lock.cleanupHandle = nil
		err := windows.UnlockFileEx(windows.Handle(lock.file.Fd()), 0, 1, 0, &lock.overlapped)
		closeErr := lock.file.Close()
		lock.file = nil
		if err != nil {
			result = fmt.Errorf("unlock host installation: %w", err)
		} else {
			result = closeErr
		}
		if closeErr == nil {
			result = errors.Join(result, cleanupCapturedLegacyHostLock(cleanupPath, cleanupIdentity, cleanupHandle))
		} else if cleanupHandle != nil {
			result = errors.Join(result, cleanupHandle.Close())
		}
	}
	legacy := lock.legacy
	lock.legacy = nil
	if legacy != nil {
		result = errors.Join(result, legacy.Close())
	}
	return result
}
