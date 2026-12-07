// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build linux || darwin

package selfupdate

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

type UpdateLock struct {
	file   *os.File
	path   string
	legacy *UpdateLock
}

func acquireUpdateLockOnce(path string) (*UpdateLock, error) {
	lock, _, err := acquireUnixUpdateLock(path, true)
	return lock, err
}

func acquireExistingUpdateLockOnce(path string) (*UpdateLock, bool, error) {
	return acquireUnixUpdateLock(path, false)
}

func openExistingUpdateLockHandle(path string) (*UpdateLock, bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("open update lock: %w", err)
	}
	return &UpdateLock{file: f, path: path}, true, nil
}

func tryAcquireUpdateLockHandle(lock *UpdateLock) error {
	if err := unix.Flock(int(lock.file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return ErrUpdateInProgress
		}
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

func acquireUnixUpdateLock(path string, create bool) (*UpdateLock, bool, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if !create && errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, !create, fmt.Errorf("open update lock: %w", err)
	}
	lock := &UpdateLock{file: f, path: path}
	if err := tryAcquireUpdateLockHandle(lock); err != nil {
		_ = f.Close()
		return nil, true, err
	}
	return lock, true, nil
}

// release drops the flock and closes the descriptor without touching the
// file name.
func (l *UpdateLock) release() error {
	err := unix.Flock(int(l.file.Fd()), unix.LOCK_UN)
	closeErr := l.file.Close()
	l.file = nil
	if err != nil {
		return fmt.Errorf("unlock update installation: %w", err)
	}
	return closeErr
}
