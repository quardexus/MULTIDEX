// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

// Window icon. Explorer draws the icon resource compiled into the executable,
// which is why the file shows the MDX mark as soon as the resource is stamped.
// The title bar, the taskbar button and Alt-Tab draw the WINDOW icon instead —
// a separate thing that webview never sets — so those three keep the system
// default no matter what the resource says. This attaches the executable's own
// icon to the window and closes that gap.

package main

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wmSetIcon = 0x0080
	iconSmall = 0 // title bar, Alt-Tab list entries
	iconBig   = 1 // taskbar button, Alt-Tab overlay
)

var (
	shell32DLL        = windows.NewLazySystemDLL("shell32.dll")
	user32DLL         = windows.NewLazySystemDLL("user32.dll")
	procExtractIconEx = shell32DLL.NewProc("ExtractIconExW")
	procSendMessageW  = user32DLL.NewProc("SendMessageW")
)

// setWindowIcon hands the window the first icon group of the running executable.
// ExtractIconEx is used rather than LoadImage with a resource id because the id
// belongs to whatever stamped the resource, while file index 0 is stable — and
// the call returns handles already sized to the system's large/small metrics,
// so neither surface gets a rescaled blur.
//
// Best effort by design: a build with no icon resource (single-app products
// carry their own mark, not MDX) leaves the default in place instead of failing.
func setWindowIcon(window unsafe.Pointer) {
	if window == nil {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	path, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return
	}

	var large, small windows.Handle
	procExtractIconEx.Call(
		uintptr(unsafe.Pointer(path)),
		0, // first icon group in the image
		uintptr(unsafe.Pointer(&large)),
		uintptr(unsafe.Pointer(&small)),
		1,
	)

	hwnd := uintptr(window)
	if large != 0 {
		procSendMessageW.Call(hwnd, wmSetIcon, iconBig, uintptr(large))
	}
	if small != 0 {
		procSendMessageW.Call(hwnd, wmSetIcon, iconSmall, uintptr(small))
	}
}
