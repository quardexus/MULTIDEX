// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build cgo

package webview

import "embed"

// cgo does not track headers outside the package directory. Register the
// vendored headers as build inputs so changes invalidate native object caches.
// The blank variable has no runtime reader; no header data is needed at runtime.
//
//go:embed libs/webview/include/*.h libs/mswebview2/include/*.h
var _ embed.FS
