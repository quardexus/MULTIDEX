// SPDX-License-Identifier: BSD-3-Clause
//go:build !windows

package main

import (
	"github.com/quardexus/multidex/internal/api"
	"github.com/quardexus/multidex/internal/webview"
)

// Native tab transfer currently requires the Windows physical-input adapter.
// Keep common desktop startup linkable without installing bindings or granting
// unsupported detach authority on other platforms.
func startModuleWindows(webview.WebView, *api.Server, string, string) func() {
	return func() {}
}
