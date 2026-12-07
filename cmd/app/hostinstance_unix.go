// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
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

func removePlatformCapturedHostLock(path string, captured os.FileInfo, retained *os.File) error {
	if retained == nil {
		return errors.New("retained legacy host lock handle is unavailable")
	}
	if err := unix.Flock(int(retained.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			// Another current or legacy process acquired the released inode.
			// Preserve its live lock pathname rather than splitting the
			// cross-version lock namespace.
			return nil
		}
		return fmt.Errorf("reacquire released legacy host lock: %w", err)
	}
	named, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !sameCapturedHostLockFile(captured, named) {
		return nil
	}
	return os.Remove(path)
}

type hostFileLock struct {
	file            *os.File
	legacy          *hostFileLock
	cleanupPath     string
	cleanupIdentity os.FileInfo
	cleanupHandle   *os.File
}

func tryAcquireHostFileLock(path string) (*hostFileLock, error) {
	return acquireHostFileLock(path, true)
}

func tryAcquireExistingHostFileLock(path string) (*hostFileLock, bool, error) {
	lock, err := acquireHostFileLock(path, false)
	if errors.Is(err, os.ErrNotExist) {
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

func acquireHostFileLock(path string, create bool) (*hostFileLock, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open host lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, errHostFileLocked
		}
		return nil, fmt.Errorf("lock host installation: %w", err)
	}
	return &hostFileLock{file: file}, nil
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
		err := unix.Flock(int(lock.file.Fd()), unix.LOCK_UN)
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
