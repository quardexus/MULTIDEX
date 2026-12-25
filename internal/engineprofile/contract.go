// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package engineprofile owns the private command-line contract that carries
// the hidden WaveCut WebView2 user-data folder into its child process.
package engineprofile

import (
	"net/url"
	"strings"
)

const (
	HostFlag           = "--builtin-engine-host"
	UserDataFolderFlag = "--webview2-user-data-folder"
	// RuntimeDirectoryEnv is a private parent-to-child contract. The desktop
	// host sets it to multistor/runtime/wavecut so the native child never uses
	// the executable directory as its inherited working directory.
	RuntimeDirectoryEnv = "MULTIDEX_ENGINE_RUNTIME_DIRECTORY"
	// LifetimePipeEnv opts a native engine into its parent's private stdin
	// lifetime pipe. EOF asks the owning UI thread to close the WebView cleanly.
	LifetimePipeEnv = "MULTIDEX_ENGINE_LIFETIME_PIPE"
	// BootEnv carries the secret of the engine page. Other accounts of the
	// computer can read a command line, but not an environment.
	BootEnv = "MULTIDEX_ENGINE_BOOT"
)

// PageURL adds that secret to the page address from the command line.
func PageURL(address, boot string) string {
	if boot == "" {
		return address
	}
	return strings.Replace(address, "?", "?boot="+url.QueryEscape(boot)+"&", 1)
}
