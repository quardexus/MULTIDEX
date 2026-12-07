// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build darwin

package webview

/*
#cgo darwin CFLAGS: -fblocks
#cgo darwin LDFLAGS: -framework Cocoa -framework WebKit
#include "webview.h"
#include <stdlib.h>
int CgoPackageDownloadInstall(void *browser, const char *origin, void **owned);
int CgoPackageDownloadClose(void *owned);
*/
import "C"

import (
	"fmt"
	"net/url"
	"unsafe"
)

// EnablePackageDownloads installs an owner-scoped native package save handler.
// Call on the UI thread, before navigating the full desktop shell. The origin is
// supplied by the host, never by web content. No filesystem path is accepted.
func EnablePackageDownloads(view WebView, origin string) error {
	w, ok := view.(*webview)
	if !ok || w == nil {
		return fmt.Errorf("package download owner unavailable")
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("package download shell origin invalid")
	}
	cOrigin := C.CString(origin)
	defer C.free(unsafe.Pointer(cOrigin))
	browser := C.webview_get_native_handle(w.w, C.WEBVIEW_NATIVE_HANDLE_KIND_BROWSER_CONTROLLER)
	if w.packageDownloadHandle != nil {
		return fmt.Errorf("package download owner already installed")
	}
	var owned unsafe.Pointer
	if code := int(C.CgoPackageDownloadInstall(browser, cOrigin, &owned)); code != 0 {
		return fmt.Errorf("package download adapter unavailable (%d)", code)
	}
	w.packageDownloadHandle = owned
	return nil
}

// StopPackageDownloads runs on the UI thread before shutdown draining. The
// owned token remains valid even after the engine clears its browser handle.
// A close-to-tray transition must not call this permanent teardown operation.
func StopPackageDownloads(view WebView) bool {
	w, ok := view.(*webview)
	if !ok || w == nil || w.packageDownloadHandle == nil {
		return true
	}
	owned := w.packageDownloadHandle
	w.packageDownloadHandle = nil // detach before any reentrant Cocoa completion
	return C.CgoPackageDownloadClose(owned) != 0
}

func stopPackageDownloads(w *webview) { StopPackageDownloads(w) }
