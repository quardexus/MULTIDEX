//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	consoleKernel32           = windows.NewLazySystemDLL("kernel32.dll")
	consoleUser32             = windows.NewLazySystemDLL("user32.dll")
	procGetConsoleProcessList = consoleKernel32.NewProc("GetConsoleProcessList")
	procGetConsoleWindow      = consoleKernel32.NewProc("GetConsoleWindow")
	procFreeConsole           = consoleKernel32.NewProc("FreeConsole")
	procShowConsoleWindow     = consoleUser32.NewProc("ShowWindow")
)

// prepareProcessConsole complements the consoleAllocationPolicy=detached
// application manifest. The executable deliberately remains a CUI image so
// cmd.exe and PowerShell wait for --console/--server and give those modes their
// existing console (or redirected stdio) synchronously.
//
// Windows 11 24H2+ honours the manifest and does not allocate a console for an
// Explorer launch. Older Windows versions ignore that policy and allocate a
// private console before main runs. Only that private, single-client console
// is hidden and released here. A caller's console is never hidden or detached,
// and terminal modes return without reopening os.Std* so server pipe
// redirection remains intact.
func prepareProcessConsole(terminalMode bool) {
	if terminalMode {
		return
	}

	var processIDs [2]uint32
	count, _, _ := procGetConsoleProcessList.Call(
		uintptr(unsafe.Pointer(&processIDs[0])),
		uintptr(len(processIDs)),
	)
	if !privateProcessConsole(count, processIDs, uint32(windows.GetCurrentProcessId())) {
		return
	}

	// SW_HIDE is safe only after the process-list check proves this is our own
	// legacy allocation. In particular, never hide the parent shell's window.
	if window, _, _ := procGetConsoleWindow.Call(); window != 0 {
		const swHide = 0
		procShowConsoleWindow.Call(window, swHide)
	}
	procFreeConsole.Call()
}

func privateProcessConsole(count uintptr, processIDs [2]uint32, currentProcessID uint32) bool {
	return count == 1 && processIDs[0] == currentProcessID
}
