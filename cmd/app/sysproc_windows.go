//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import "syscall"

// updaterHelperSysProcAttr detaches the update helper from the dying GUI. The
// helper is a CUI process with no user interface, so its private console is
// deliberately hidden through STARTUPINFO.
func updaterHelperSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		CreationFlags: 0x00000010, // CREATE_NEW_CONSOLE
		HideWindow:    true,
	}
}

// updaterRelaunchSysProcAttr detaches a replacement GUI without setting
// STARTF_USESHOWWINDOW. HideWindow would force the WebView's first ShowWindow
// call to use SW_HIDE and leave an otherwise healthy replacement invisible.
// CREATE_NO_WINDOW suppresses a console without changing the GUI show state.
func updaterRelaunchSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}
