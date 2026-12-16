// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	fallbackTrayClassName = "MultidexBrowserFallbackTray"

	fbWSPopup        = 0x80000000
	fbWSExToolWindow = 0x00000080
	fbWSExNoActivate = 0x08000000

	fbWMNull         = 0x0000
	fbWMDestroy      = 0x0002
	fbWMEndSession   = 0x0016
	fbWMLButtonUp    = 0x0202
	fbWMLButtonDbl   = 0x0203
	fbWMRButtonUp    = 0x0205
	fbWMContextMenu  = 0x007B
	fbWMUser         = 0x0400
	fbWMApp          = 0x8000
	fbWMTrayCallback = fbWMApp + 0x271
	fbWMTrayClose    = fbWMApp + 0x272

	fbNINSelect    = fbWMUser + 0
	fbNINKeySelect = fbWMUser + 1

	fbNIMAdd        = 0x00000000
	fbNIMDelete     = 0x00000002
	fbNIMSetVersion = 0x00000004

	fbNIFMessage = 0x00000001
	fbNIFIcon    = 0x00000002
	fbNIFTip     = 0x00000004
	fbNIFShowTip = 0x00000080

	fbNotifyIconVersion4 = 4

	fbMFString    = 0x00000000
	fbMFSeparator = 0x00000800

	fbTPMReturnCmd   = 0x0100
	fbTPMNoNotify    = 0x0080
	fbTPMRightButton = 0x0002

	fbIDIApplication          = 32512
	fbErrorClassAlreadyExists = 1410

	fbMenuCmdOpen = 1
	fbMenuCmdQuit = 2
)

var (
	fallbackTrayKernel32               = windows.NewLazySystemDLL("kernel32.dll")
	fallbackTrayProcGetModuleHandleW   = fallbackTrayKernel32.NewProc("GetModuleHandleW")
	fallbackTrayProcShellNotifyIconW   = shell32DLL.NewProc("Shell_NotifyIconW")
	fallbackTrayProcRegisterClassExW   = user32DLL.NewProc("RegisterClassExW")
	fallbackTrayProcCreateWindowExW    = user32DLL.NewProc("CreateWindowExW")
	fallbackTrayProcDestroyWindow      = user32DLL.NewProc("DestroyWindow")
	fallbackTrayProcDefWindowProcW     = user32DLL.NewProc("DefWindowProcW")
	fallbackTrayProcGetMessageW        = user32DLL.NewProc("GetMessageW")
	fallbackTrayProcTranslateMessage   = user32DLL.NewProc("TranslateMessage")
	fallbackTrayProcDispatchMessageW   = user32DLL.NewProc("DispatchMessageW")
	fallbackTrayProcPostMessageW       = user32DLL.NewProc("PostMessageW")
	fallbackTrayProcPostQuitMessage    = user32DLL.NewProc("PostQuitMessage")
	fallbackTrayProcRegisterWindowMsgW = user32DLL.NewProc("RegisterWindowMessageW")
	fallbackTrayProcCreatePopupMenu    = user32DLL.NewProc("CreatePopupMenu")
	fallbackTrayProcAppendMenuW        = user32DLL.NewProc("AppendMenuW")
	fallbackTrayProcSetMenuDefaultItem = user32DLL.NewProc("SetMenuDefaultItem")
	fallbackTrayProcTrackPopupMenu     = user32DLL.NewProc("TrackPopupMenu")
	fallbackTrayProcDestroyMenu        = user32DLL.NewProc("DestroyMenu")
	fallbackTrayProcGetCursorPos       = user32DLL.NewProc("GetCursorPos")
	fallbackTrayProcSetForegroundWin   = user32DLL.NewProc("SetForegroundWindow")
	fallbackTrayProcLoadIconW          = user32DLL.NewProc("LoadIconW")
	fallbackTrayProcDestroyIcon        = user32DLL.NewProc("DestroyIcon")
)

type fbWndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     windows.Handle
	hIcon         windows.Handle
	hCursor       windows.Handle
	hbrBackground windows.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       windows.Handle
}

type fbNotifyIconDataW struct {
	cbSize           uint32
	hWnd             windows.Handle
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            windows.Handle
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         windows.GUID
	hBalloonIcon     windows.Handle
}

type fbPoint struct {
	X int32
	Y int32
}

type fbMsg struct {
	HWnd    windows.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      fbPoint
}

var (
	fallbackTrayWndProcOnce sync.Once
	fallbackTrayWndProcPtr  uintptr
	fallbackTrayInstancesMu sync.Mutex
	fallbackTrayInstances   = map[windows.Handle]*windowsFallbackTray{}
)

func getFallbackTrayWndProc() uintptr {
	fallbackTrayWndProcOnce.Do(func() {
		fallbackTrayWndProcPtr = syscall.NewCallback(windowsFallbackTrayWndProc)
	})
	return fallbackTrayWndProcPtr
}

func registerFallbackTrayInstance(hwnd windows.Handle, tray *windowsFallbackTray) {
	fallbackTrayInstancesMu.Lock()
	fallbackTrayInstances[hwnd] = tray
	fallbackTrayInstancesMu.Unlock()
}

func lookupFallbackTrayInstance(hwnd windows.Handle) *windowsFallbackTray {
	fallbackTrayInstancesMu.Lock()
	tray := fallbackTrayInstances[hwnd]
	fallbackTrayInstancesMu.Unlock()
	return tray
}

func unregisterFallbackTrayInstance(hwnd windows.Handle) {
	fallbackTrayInstancesMu.Lock()
	delete(fallbackTrayInstances, hwnd)
	fallbackTrayInstancesMu.Unlock()
}

type windowsFallbackTray struct {
	hwnd           windows.Handle
	icon           fbNotifyIconDataW
	ownedIcon      bool
	iconAdded      bool
	taskbarCreated uint32
	openLabel      string
	quitLabel      string
	onOpen         func()
	onQuit         func()
	done           chan struct{}
	closeOnce      sync.Once
}

func startBrowserFallbackTray(tooltip string, onOpen, onQuit func()) (fallbackTrayHandle, error) {
	tray := &windowsFallbackTray{
		openLabel: "Open in browser",
		quitLabel: "Exit",
		onOpen:    onOpen,
		onQuit:    onQuit,
		done:      make(chan struct{}),
	}
	ready := make(chan error, 1)
	go tray.run(tooltip, ready)
	if err := <-ready; err != nil {
		<-tray.done
		return nil, err
	}
	return tray, nil
}

func (t *windowsFallbackTray) Close() {
	if t == nil {
		return
	}
	t.closeOnce.Do(func() {
		if t.hwnd != 0 {
			_, _, _ = fallbackTrayProcPostMessageW.Call(uintptr(t.hwnd), fbWMTrayClose, 0, 0)
		}
		<-t.done
	})
}

func (t *windowsFallbackTray) run(tooltip string, ready chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(t.done)

	hInstanceRaw, _, _ := fallbackTrayProcGetModuleHandleW.Call(0)
	hInstance := windows.Handle(hInstanceRaw)

	className, err := windows.UTF16PtrFromString(fallbackTrayClassName)
	if err != nil {
		ready <- err
		return
	}
	cls := fbWndClassExW{
		cbSize:        uint32(unsafe.Sizeof(fbWndClassExW{})),
		lpfnWndProc:   getFallbackTrayWndProc(),
		hInstance:     hInstance,
		lpszClassName: className,
	}
	atom, _, regErr := fallbackTrayProcRegisterClassExW.Call(uintptr(unsafe.Pointer(&cls)))
	if atom == 0 && regErr != windows.Errno(fbErrorClassAlreadyExists) {
		ready <- fmt.Errorf("RegisterClassExW: %w", regErr)
		return
	}

	emptyTitle, _ := windows.UTF16PtrFromString("")
	// A hidden top-level tool window receives TaskbarCreated after Explorer restarts;
	// HWND_MESSAGE does not receive broadcast window messages.
	hwndRaw, _, createErr := fallbackTrayProcCreateWindowExW.Call(
		fbWSExToolWindow|fbWSExNoActivate,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(emptyTitle)),
		fbWSPopup,
		0, 0, 0, 0,
		0, 0,
		uintptr(hInstance),
		0,
	)
	if hwndRaw == 0 {
		ready <- fmt.Errorf("CreateWindowExW: %w", createErr)
		return
	}
	t.hwnd = windows.Handle(hwndRaw)
	if msgName, err := windows.UTF16PtrFromString("TaskbarCreated"); err == nil {
		msgID, _, _ := fallbackTrayProcRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(msgName)))
		t.taskbarCreated = uint32(msgID)
	}

	hIcon, owned := loadFallbackTrayIcon()
	t.ownedIcon = owned
	t.icon = fbNotifyIconDataW{
		cbSize:           uint32(unsafe.Sizeof(fbNotifyIconDataW{})),
		hWnd:             t.hwnd,
		uID:              1,
		uFlags:           fbNIFMessage | fbNIFIcon | fbNIFTip | fbNIFShowTip,
		uCallbackMessage: fbWMTrayCallback,
		hIcon:            hIcon,
	}
	copyUTF16Z(t.icon.szTip[:], tooltip)

	registerFallbackTrayInstance(t.hwnd, t)
	t.addIcon()
	ready <- nil

	var msg fbMsg
	for {
		ret, _, _ := fallbackTrayProcGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = fallbackTrayProcTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = fallbackTrayProcDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	t.removeIcon()
	unregisterFallbackTrayInstance(t.hwnd)
	if t.ownedIcon && t.icon.hIcon != 0 {
		_, _, _ = fallbackTrayProcDestroyIcon.Call(uintptr(t.icon.hIcon))
		t.icon.hIcon = 0
	}
}

func (t *windowsFallbackTray) addIcon() {
	if t.hwnd == 0 || t.icon.hIcon == 0 {
		return
	}
	ok, _, _ := fallbackTrayProcShellNotifyIconW.Call(fbNIMAdd, uintptr(unsafe.Pointer(&t.icon)))
	t.iconAdded = ok != 0
	if t.iconAdded {
		t.icon.uVersion = fbNotifyIconVersion4
		_, _, _ = fallbackTrayProcShellNotifyIconW.Call(fbNIMSetVersion, uintptr(unsafe.Pointer(&t.icon)))
	}
}

func (t *windowsFallbackTray) removeIcon() {
	if !t.iconAdded {
		return
	}
	_, _, _ = fallbackTrayProcShellNotifyIconW.Call(fbNIMDelete, uintptr(unsafe.Pointer(&t.icon)))
	t.iconAdded = false
}

func (t *windowsFallbackTray) showContextMenu() {
	menuRaw, _, _ := fallbackTrayProcCreatePopupMenu.Call()
	if menuRaw == 0 {
		return
	}
	defer fallbackTrayProcDestroyMenu.Call(menuRaw)

	openLabel, err := windows.UTF16PtrFromString(t.openLabel)
	if err != nil {
		return
	}
	quitLabel, err := windows.UTF16PtrFromString(t.quitLabel)
	if err != nil {
		return
	}
	_, _, _ = fallbackTrayProcAppendMenuW.Call(menuRaw, fbMFString, fbMenuCmdOpen, uintptr(unsafe.Pointer(openLabel)))
	_, _, _ = fallbackTrayProcAppendMenuW.Call(menuRaw, fbMFSeparator, 0, 0)
	_, _, _ = fallbackTrayProcAppendMenuW.Call(menuRaw, fbMFString, fbMenuCmdQuit, uintptr(unsafe.Pointer(quitLabel)))
	_, _, _ = fallbackTrayProcSetMenuDefaultItem.Call(menuRaw, fbMenuCmdOpen, 0)

	var pos fbPoint
	_, _, _ = fallbackTrayProcGetCursorPos.Call(uintptr(unsafe.Pointer(&pos)))
	_, _, _ = fallbackTrayProcSetForegroundWin.Call(uintptr(t.hwnd))
	cmd, _, _ := fallbackTrayProcTrackPopupMenu.Call(
		menuRaw,
		fbTPMReturnCmd|fbTPMNoNotify|fbTPMRightButton,
		uintptr(pos.X),
		uintptr(pos.Y),
		0,
		uintptr(t.hwnd),
		0,
	)
	_, _, _ = fallbackTrayProcPostMessageW.Call(uintptr(t.hwnd), fbWMNull, 0, 0)
	switch cmd {
	case fbMenuCmdOpen:
		if t.onOpen != nil {
			go t.onOpen()
		}
	case fbMenuCmdQuit:
		if t.onQuit != nil {
			go t.onQuit()
		}
	}
}

func windowsFallbackTrayWndProc(hwnd uintptr, message uint32, wp, lp uintptr) uintptr {
	tray := lookupFallbackTrayInstance(windows.Handle(hwnd))
	if tray != nil {
		if tray.taskbarCreated != 0 && message == tray.taskbarCreated {
			tray.iconAdded = false
			tray.addIcon()
			return 0
		}
		switch message {
		case fbWMTrayCallback:
			event := uint32(lp & 0xFFFF)
			switch event {
			case fbWMLButtonUp, fbWMLButtonDbl, fbNINSelect, fbNINKeySelect:
				if tray.onOpen != nil {
					go tray.onOpen()
				}
			case fbWMRButtonUp, fbWMContextMenu:
				tray.showContextMenu()
			}
			return 0
		case fbWMTrayClose:
			tray.removeIcon()
			_, _, _ = fallbackTrayProcDestroyWindow.Call(hwnd)
			return 0
		case fbWMEndSession:
			if wp != 0 && tray.onQuit != nil {
				go tray.onQuit()
			}
			return 0
		case fbWMDestroy:
			tray.removeIcon()
			_, _, _ = fallbackTrayProcPostQuitMessage.Call(0)
			return 0
		}
	}
	ret, _, _ := fallbackTrayProcDefWindowProcW.Call(hwnd, uintptr(message), wp, lp)
	return ret
}

func loadFallbackTrayIcon() (windows.Handle, bool) {
	if exe, err := os.Executable(); err == nil {
		if path, err := windows.UTF16PtrFromString(exe); err == nil {
			var large, small windows.Handle
			count, _, _ := procExtractIconEx.Call(
				uintptr(unsafe.Pointer(path)),
				0,
				uintptr(unsafe.Pointer(&large)),
				uintptr(unsafe.Pointer(&small)),
				1,
			)
			if count > 0 {
				if small != 0 {
					if large != 0 {
						_, _, _ = fallbackTrayProcDestroyIcon.Call(uintptr(large))
					}
					return small, true
				}
				if large != 0 {
					return large, true
				}
			}
		}
	}
	fallback, _, _ := fallbackTrayProcLoadIconW.Call(0, fbIDIApplication)
	return windows.Handle(fallback), false
}

func copyUTF16Z(dst []uint16, text string) {
	if len(dst) == 0 {
		return
	}
	encoded, err := windows.UTF16FromString(text)
	if err != nil {
		dst[0] = 0
		return
	}
	if len(encoded) > len(dst) {
		copy(dst[:len(dst)-1], encoded[:len(dst)-1])
		dst[len(dst)-1] = 0
		return
	}
	copy(dst, encoded)
}
