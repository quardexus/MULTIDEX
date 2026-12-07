// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package webview

/*
#define WEBVIEW_HEADER
#include "webview.h"
#include <stdlib.h>
int CgoWebViewConfigureDesktopMenu(webview_t, const char *const *, size_t);
int CgoWebViewSetDesktopMenuLabels(webview_t, const char *const *, size_t);
*/
import "C"

import (
	"errors"
	"runtime"
	"unsafe"
)

type DesktopMenuLabels struct {
	Application string `json:"application"`
	Quit        string `json:"quit"`
	Edit        string `json:"edit"`
	Undo        string `json:"undo"`
	Redo        string `json:"redo"`
	Cut         string `json:"cut"`
	Copy        string `json:"copy"`
	Paste       string `json:"paste"`
	SelectAll   string `json:"selectAll"`
	Settings    string `json:"settings"`
	Hide        string `json:"hide"`
	File        string `json:"file"`
	Window      string `json:"window"`
	Close       string `json:"close"`
	Minimize    string `json:"minimize"`
}

func DefaultDesktopMenuLabels(application string) DesktopMenuLabels {
	return DesktopMenuLabels{application, "Quit", "Edit", "Undo", "Redo", "Cut", "Copy", "Paste", "Select All", "Settings…", "Hide", "File", "Window", "Close", "Minimize"}
}

func desktopMenuStrings(labels DesktopMenuLabels) ([]*C.char, func(), error) {
	// Older shell documents supply only the original edit labels. Preserve that
	// payload while giving new standard commands usable labels immediately.
	for value, fallback := range map[*string]string{&labels.Settings: "Settings…", &labels.Hide: "Hide", &labels.File: "File", &labels.Window: "Window", &labels.Close: "Close", &labels.Minimize: "Minimize"} {
		if *value == "" {
			*value = fallback
		}
	}
	values := []string{labels.Application, labels.Quit, labels.Edit, labels.Undo, labels.Redo,
		labels.Cut, labels.Copy, labels.Paste, labels.SelectAll, labels.Settings, labels.Hide, labels.File, labels.Window, labels.Close, labels.Minimize}
	for _, value := range values {
		if !validTrayLabel(value) {
			return nil, nil, errors.New("desktop menu labels must be nonempty UTF-8 text without NUL")
		}
	}
	strings := make([]*C.char, len(values))
	for i, value := range values {
		strings[i] = C.CString(value)
	}
	return strings, func() {
		for _, value := range strings {
			C.free(unsafe.Pointer(value))
		}
	}, nil
}

// ConfigureDesktopMenu is an explicit desktop-host opt-in on the UI thread,
// after ConfigureTray installed OnApplicationQuit. It never replaces an
// existing foreign main menu or installs a menu for hidden/external windows.
// A pre-existing menu receives only missing standard shortcuts. Each foreign
// shortcut is preserved independently; it does not suppress unrelated actions.
// A skipped status is diagnostic, not evidence that shortcuts were repaired.
func ConfigureDesktopMenu(view WebView, labels DesktopMenuLabels) (string, error) {
	if runtime.GOOS != "darwin" {
		return "unsupported_platform", nil
	}
	w, ok := view.(*webview)
	if !ok || w == nil || w.w == nil {
		return "", errors.New("desktop menu requires an active native webview")
	}
	values, release, err := desktopMenuStrings(labels)
	if err != nil {
		return "", err
	}
	defer release()
	result := C.CgoWebViewConfigureDesktopMenu(w.w, (**C.char)(unsafe.Pointer(&values[0])), C.size_t(len(values)))
	switch result {
	case 1:
		return "installed", nil
	case 2:
		return "skipped_existing_menu", nil
	case 3:
		return "augmented_existing_menu", nil
	case 4:
		return "skipped_conflicting_edit_commands", nil
	case 0:
		return "skipped_not_desktop", nil
	default:
		return "", errors.New("desktop menu must be configured on the native UI thread")
	}
}

// SetDesktopMenuLabels changes only this host's already-owned menu. It never
// creates menus, changes key equivalents, targets, first responder or focus.
func SetDesktopMenuLabels(view WebView, labels DesktopMenuLabels) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	w, ok := view.(*webview)
	if !ok || w == nil || w.w == nil {
		return false
	}
	values, release, err := desktopMenuStrings(labels)
	if err != nil {
		return false
	}
	defer release()
	return C.CgoWebViewSetDesktopMenuLabels(w.w, (**C.char)(unsafe.Pointer(&values[0])), C.size_t(len(values))) != 0
}
