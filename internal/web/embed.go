// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !packedweb

package web

import (
	"embed"
	"io/fs"
)

//go:embed all:webapp
var webFS embed.FS

// FS returns the embedded webapp filesystem.
func FS() (fs.FS, error) {
	return fs.Sub(webFS, "webapp")
}
