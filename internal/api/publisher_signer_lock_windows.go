//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
package api

import (
	"golang.org/x/sys/windows"
	"os"
)

func tryPublisherSignerLock(file *os.File) (func(), error) {
	position := &windows.Overlapped{}
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, position); err != nil {
		return nil, err
	}
	return func() { _ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, position) }, nil
}
