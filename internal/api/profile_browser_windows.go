// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package api

import (
	"fmt"
	"syscall"
	"unsafe"
)

func openExternalBrowserURL(targetURL string) error {
	if _, err := parseHTTPURL(targetURL); err != nil {
		return err
	}
	verb, err := syscall.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	target, err := syscall.UTF16PtrFromString(targetURL)
	if err != nil {
		return err
	}
	shellExecute := syscall.NewLazyDLL("shell32.dll").NewProc("ShellExecuteW")
	result, _, callErr := shellExecute.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0,
		0,
		1,
	)
	if result <= 32 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return fmt.Errorf("ShellExecuteW returned %d: %w", result, callErr)
		}
		return fmt.Errorf("ShellExecuteW returned %d", result)
	}
	return nil
}
