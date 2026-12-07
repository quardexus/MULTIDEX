// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows && !linux && !darwin

package selfupdate

import (
	"errors"
	"fmt"
	"os"
)

// Unsupported desktop targets retain a conservative exclusive-create fallback.
// Official desktop builds are Windows, Linux and macOS and use OS locks above.
type UpdateLock struct {
	file   *os.File
	path   string
	legacy *UpdateLock
}

func acquireUpdateLockOnce(path string) (*UpdateLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if os.IsExist(err) {
		return nil, ErrUpdateInProgress
	}
	if err != nil {
		return nil, fmt.Errorf("create update lock: %w", err)
	}
	return &UpdateLock{file: f, path: path}, nil
}

func acquireExistingUpdateLockOnce(path string) (*UpdateLock, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("inspect existing update lock: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, true, fmt.Errorf("existing update lock is not a plain file")
	}
	// Unsupported targets have only exclusive-create locking. Treat an
	// existing legacy name as held rather than modifying or replacing it.
	return nil, true, ErrUpdateInProgress
}

func openExistingUpdateLockHandle(path string) (*UpdateLock, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, fmt.Errorf("inspect existing update lock: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, true, fmt.Errorf("existing update lock is not a plain file")
	}
	return nil, true, ErrUpdateInProgress
}

func tryAcquireUpdateLockHandle(_ *UpdateLock) error { return ErrUpdateInProgress }

func closeUpdateLockHandle(lock *UpdateLock) error {
	if lock == nil || lock.file == nil {
		return nil
	}
	err := lock.file.Close()
	lock.file = nil
	return err
}

func (l *UpdateLock) release() error {
	err := l.file.Close()
	l.file = nil
	return err
}
