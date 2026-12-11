// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

// singleapp.go declares the single-app build-time configuration variables and
// the helper that reports whether the binary was baked for single-app mode.
// These values are populated via `-ldflags -X main.<var>=...` at build time and
// are consumed by main() to launch directly into a single module's UI.

// ── Single-App Mode (set via -ldflags -X at build time) ─────────────────────
// When singleApp is non-empty, Multidex launches directly into that module's
// UI with no shell (no sidebar, no navigation). The module config is baked
// into the binary — dexus.yml is not required.
//
// Build example:
//
//	go build -ldflags="-s -w -H=windowsgui \
//	  -X main.singleApp=example-app \
//	  -X 'main.singleAppCommand=php -S 0.0.0.0:${PORT} index.php' \
//	  -X main.singleAppWorkdir=modules/example-app \
//	  -X 'main.singleAppTitle=Example App'" \
//	  -o example-app.exe ./cmd/app/
var (
	singleApp              string // module name (e.g. "example-app")
	singleAppCommand       string // startup command with ${PORT} placeholder
	singleAppWorkdir       string // working directory for the module
	singleAppTitle         string // window title (defaults to singleApp if empty)
	singleAppBin           string // filename of embedded binary (e.g. "example-server.exe")
	singleAppUpdateProduct string // update channel override (e.g. "example-app"); defaults to "multidex"
	singleAppVersion       string // version override (e.g. "0.2.10"); defaults to config.Default().Version
)

// mediaManagerDB is the database file the wrapped app keeps in its storage
// directory; buildSingleAppYAML passes its path to the module.
const mediaManagerDB = "media.db"

func isSingleAppMode() bool { return singleApp != "" }
