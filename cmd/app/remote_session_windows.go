//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var querySessionInfo = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")

func init() {
	desktopRDP = currentSessionRDP
}

// Ask about our own Windows session. The process can survive a reconnect
// from the console to Remote Desktop, so never cache the transport.
func currentSessionRDP() bool {
	const currentSession = 0xffffffff
	const clientProtocolType = 16 // WTSClientProtocolType
	if querySessionInfo.Find() != nil {
		return false
	}
	var protocol *uint16
	var size uint32
	ok, _, _ := querySessionInfo.Call(0, currentSession, clientProtocolType,
		uintptr(unsafe.Pointer(&protocol)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 || protocol == nil {
		return false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(protocol)))
	return sessionUsesRDP(protocol, size)
}

func sessionUsesRDP(protocol *uint16, size uint32) bool {
	return protocol != nil && size >= 2 && *protocol == 2
}
