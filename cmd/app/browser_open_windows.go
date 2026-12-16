// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procShellExecuteW = shell32DLL.NewProc("ShellExecuteW")

const swShowNormal = 1

func openURLInDefaultBrowser(targetURL string) error {
	validated, err := validateBrowserFallbackURL(targetURL)
	if err != nil {
		return err
	}
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(validated)
	if err != nil {
		return err
	}
	// ShellExecuteW returns an HINSTANCE > 32 on success; values <= 32 indicate
	// documented ShellExecute error codes.
	ret, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0,
		0,
		uintptr(swShowNormal),
	)
	if ret <= 32 {
		if callErr != nil && callErr != windows.ERROR_SUCCESS {
			return fmt.Errorf("ShellExecuteW failed (code %d): %w", ret, callErr)
		}
		return fmt.Errorf("ShellExecuteW failed with code %d", ret)
	}
	return nil
}
