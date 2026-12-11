// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build builtinengine

// Package enginedist carries the built-in inference engine dist (the patched
// Bonsai WebGPU build) inside the release binary as one deflated zip:
// release builds stage ./dist.zip (without the Firefox/Safari compat wasm the
// WebView2 host never selects) and compiles with -tags builtinengine; plain
// `go build` skips the payload entirely (see embed_stub.go).
package enginedist

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"io/fs"
)

//go:embed dist.zip
var distZip []byte

// FS returns the embedded engine dist; files decompress on access.
func FS() (fs.FS, bool) {
	r, err := zip.NewReader(bytes.NewReader(distZip), int64(len(distZip)))
	if err != nil {
		return nil, false
	}
	return r, true
}
