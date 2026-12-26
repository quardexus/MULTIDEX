//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// replaceWait is how long another program, an antivirus above all, may read
// the file: Windows refuses to replace it meanwhile.
var replaceWait = 2 * time.Second

func replace(from, to string) error {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	for pause, until := time.Millisecond, time.Now().Add(replaceWait); ; pause = min(2*pause, 50*time.Millisecond) {
		err := windows.MoveFileEx(fromPtr, toPtr, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
		if err == nil || !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
			!replaceable(toPtr) || time.Now().After(until) {
			return err
		}
		time.Sleep(pause)
	}
}

// replaceable is false for what stays refused however long one waits.
func replaceable(path *uint16) bool {
	attributes, err := windows.GetFileAttributes(path)
	return err != nil || attributes&(windows.FILE_ATTRIBUTE_READONLY|windows.FILE_ATTRIBUTE_DIRECTORY) == 0
}

// renameIfAbsent moves from to to only when to does not exist; it reports
// os.ErrExist otherwise.
func renameIfAbsent(from, to string) error {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	err = windows.MoveFileEx(fromPtr, toPtr, windows.MOVEFILE_WRITE_THROUGH)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return fmt.Errorf("%s: %w", to, os.ErrExist)
	}
	return err
}

func pathEqual(a, b string) bool { return strings.EqualFold(a, b) }

// MOVEFILE_WRITE_THROUGH flushes the rename metadata before returning.
func syncParentDirectory(string) error { return nil }
