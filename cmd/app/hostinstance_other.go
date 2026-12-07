// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows && !linux && !darwin

package main

import (
	"errors"
	"fmt"
	"os"
)

func samePlatformHostLockIdentity(_, _ os.FileInfo) bool { return true }

func retainPlatformHostLockIdentity(path string, captured os.FileInfo) (*os.File, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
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

func removePlatformCapturedHostLock(path string, _ os.FileInfo, _ *os.File) error {
	return os.Remove(path)
}

// Official desktop targets use LockFileEx or flock. Unsupported targets keep
// a conservative exclusive-create fallback.
type hostFileLock struct {
	file            *os.File
	path            string
	legacy          *hostFileLock
	cleanupPath     string
	cleanupIdentity os.FileInfo
	cleanupHandle   *os.File
}

func tryAcquireHostFileLock(path string) (*hostFileLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if os.IsExist(err) {
		return nil, errHostFileLocked
	}
	if err != nil {
		return nil, fmt.Errorf("create host lock: %w", err)
	}
	return &hostFileLock{file: file, path: path}, nil
}

func tryAcquireExistingHostFileLock(path string) (*hostFileLock, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("inspect existing host lock: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, true, fmt.Errorf("existing host lock is not a plain file")
	}
	// Unsupported targets cannot take a portable advisory lock without
	// changing the legacy file, so conservatively treat its presence as held.
	return nil, true, errHostFileLocked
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
		closeErr := lock.file.Close()
		lock.file = nil
		removeErr := os.Remove(lock.path)
		result = errors.Join(closeErr, removeErr)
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
