// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
//go:build packedweb

package web

import (
	_ "embed"
	"io/fs"
	"sync"
)

//go:embed webapp.zip
var webArchive []byte

var packedFS = sync.OnceValues(func() (fs.FS, error) { return openArchive(webArchive) })

// FS reads resources on demand, without startup extraction or writable assets.
func FS() (fs.FS, error) { return packedFS() }
