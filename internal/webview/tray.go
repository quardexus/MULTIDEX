// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package webview

/*
#define WEBVIEW_HEADER
#include "webview.h"
#include <stdlib.h>
int CgoWebViewConfigureTray(webview_t, const char *, const char *, const char *, const unsigned char *, size_t);
void CgoWebViewRemoveTray(webview_t);
void CgoWebViewRestoreWindow(webview_t);
void CgoWebViewSetTrayLabels(webview_t, const char *, const char *);
void CgoWebViewAcknowledgeApplicationTermination(void);
int CgoWebViewTrayIconSize(void);
int CgoWebViewSetTrayFrames(webview_t, int, int, const unsigned char *, const unsigned int *, int);
int CgoWebViewValidateTrayIconBGRA(int, int, const unsigned char *);
*/
import "C"

import (
	_ "embed"
	"errors"
	"log"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"
)

//go:embed tray-icon.png
var trayIcon []byte

// TrayOptions configures the native desktop menu. Callbacks run on the UI
// thread. OnQuit should cancel the host and call Terminate without blocking,
// leaving Destroy until Run has returned. A nil ShouldHideOnClose never hides.
type TrayOptions struct {
	Tooltip, ShowLabel, QuitLabel string
	ShouldHideOnClose             func() bool
	OnQuit                        func()
	// OnApplicationQuit is required on macOS. It drains host services and
	// acknowledges AppKit termination after cleanup, without destroying the
	// WebView whose native modal Run stack is still active.
	OnApplicationQuit func()
}

var trayCallbacks = struct {
	sync.Mutex
	items map[uintptr]TrayOptions
}{items: make(map[uintptr]TrayOptions)}

func validTrayLabel(text string) bool {
	return text != "" && len(text) <= 1024 && !strings.ContainsRune(text, 0) && utf8.ValidString(text)
}

// ConfigureTray installs a tray on the owning UI thread. The returned bool is
// its availability now, not a permanent capability: GTK can connect to its panel
// after Run starts. Every close checks availability again; without a tray it
// minimizes instead. Loss of the panel restores a hidden window. Unsupported
// WebView implementations return an error.
func ConfigureTray(view WebView, options TrayOptions) (bool, error) {
	w, ok := view.(*webview)
	if !ok || w == nil || w.w == nil || w.Window() == nil {
		return false, errors.New("tray requires an active native webview")
	}
	if !validTrayLabel(options.Tooltip) || !validTrayLabel(options.ShowLabel) || !validTrayLabel(options.QuitLabel) {
		return false, errors.New("tray labels must be nonempty UTF-8 text without NUL")
	}
	if runtime.GOOS == "darwin" && options.OnApplicationQuit == nil {
		return false, errors.New("macOS tray requires an application termination cleanup callback")
	}
	tip, show, quit := C.CString(options.Tooltip), C.CString(options.ShowLabel), C.CString(options.QuitLabel)
	defer C.free(unsafe.Pointer(tip))
	defer C.free(unsafe.Pointer(show))
	defer C.free(unsafe.Pointer(quit))
	icon := C.CBytes(trayIcon)
	defer C.free(icon)
	key := uintptr(w.w)
	trayCallbacks.Lock()
	trayCallbacks.items[key] = options
	trayCallbacks.Unlock()
	result := C.CgoWebViewConfigureTray(w.w, tip, show, quit, (*C.uchar)(icon), C.size_t(len(trayIcon)))
	if result < 0 {
		RemoveTray(view)
		return false, errors.New("native tray initialization failed")
	}
	if runtime.GOOS == "windows" {
		if err := installTrayAnimation(w.w); err != nil {
			log.Printf("native tray animation skipped: %v", err)
		}
	}
	return result != 0, nil
}

func installTrayAnimation(owner C.webview_t) error {
	anim, err := buildTrayAnimationFrames(int(C.CgoWebViewTrayIconSize()))
	if err != nil {
		return err
	}
	if anim.frameCount() == 0 || len(anim.bgra) == 0 {
		return errors.New("tray animation produced no frames")
	}
	delays := make([]C.uint, len(anim.delaysMS))
	for i, d := range anim.delaysMS {
		delays[i] = C.uint(d)
	}
	ok := C.CgoWebViewSetTrayFrames(
		owner,
		C.int(anim.width),
		C.int(anim.height),
		(*C.uchar)(unsafe.Pointer(&anim.bgra[0])),
		(*C.uint)(unsafe.Pointer(&delays[0])),
		C.int(anim.frameCount()),
	)
	if ok == 0 {
		return errors.New("native tray rejected animation frames")
	}
	return nil
}

func validateNativeTrayIconBGRA(width, height int, bgra []byte) bool {
	if width <= 0 || height <= 0 || len(bgra) < width*height*4 {
		return false
	}
	return C.CgoWebViewValidateTrayIconBGRA(
		C.int(width),
		C.int(height),
		(*C.uchar)(unsafe.Pointer(&bgra[0])),
	) != 0
}

// SetTrayLabels updates the existing menu in place on the UI thread.
func SetTrayLabels(view WebView, showLabel, quitLabel string) {
	w, ok := view.(*webview)
	if !ok || w == nil || w.w == nil || !validTrayLabel(showLabel) || !validTrayLabel(quitLabel) {
		return
	}
	show, quit := C.CString(showLabel), C.CString(quitLabel)
	defer C.free(unsafe.Pointer(show))
	defer C.free(unsafe.Pointer(quit))
	C.CgoWebViewSetTrayLabels(w.w, show, quit)
}

// RemoveTray detaches the icon, native callbacks and Go closures on the UI
// thread. It is a teardown operation and does not show a hidden window.
// Destroy calls it automatically; repeated removal is safe.
func RemoveTray(view WebView) {
	w, ok := view.(*webview)
	if !ok || w == nil || w.w == nil {
		return
	}
	C.CgoWebViewRemoveTray(w.w)
	trayCallbacks.Lock()
	delete(trayCallbacks.items, uintptr(w.w))
	trayCallbacks.Unlock()
}

// RestoreWindow restores and activates a retained window on the UI thread.
// It also works when no tray is configured, for duplicate-launch activation.
func RestoreWindow(view WebView) {
	w, ok := view.(*webview)
	if ok && w != nil && w.w != nil {
		C.CgoWebViewRestoreWindow(w.w)
	}
}

// AcknowledgeApplicationTermination completes a deferred AppKit Quit/logout on
// the UI thread, strictly after host/watchers/update cleanup. AppKit closes the
// retained window and process; do not destroy that active native Run stack in
// OnApplicationQuit. It has no effect without a pending request or on other OSes.
func AcknowledgeApplicationTermination() {
	C.CgoWebViewAcknowledgeApplicationTermination()
}

func dispatchTrayCallback(key uintptr, event int) (handled bool) {
	defer func() {
		if failure := recover(); failure != nil {
			log.Printf("native tray callback failed: %v", failure)
			handled = false
		}
	}()
	trayCallbacks.Lock()
	options, found := trayCallbacks.items[key]
	trayCallbacks.Unlock()
	if !found {
		return false
	}
	switch event {
	case 0:
		return options.ShouldHideOnClose != nil && options.ShouldHideOnClose()
	case 1:
		if options.OnQuit != nil {
			options.OnQuit()
			return true
		}
	case 2:
		if options.OnApplicationQuit != nil {
			options.OnApplicationQuit()
			return true
		}
	}
	return false
}

//export _webviewTrayGoCallback
func _webviewTrayGoCallback(owner C.webview_t, event C.int) C.int {
	return boolToInt(dispatchTrayCallback(uintptr(owner), int(event)))
}
