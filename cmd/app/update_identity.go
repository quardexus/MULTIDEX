// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import "runtime"

// nativeUpdateIdentity is the release identity of the executable hosting the
// current WebView. In single-app builds this intentionally differs from the
// embedded module's own version.
type nativeUpdateIdentity struct {
	Product  string `json:"product"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
}

func makeNativeUpdateIdentity(product, version string) nativeUpdateIdentity {
	if product == "" {
		product = "multidex"
	}
	return nativeUpdateIdentity{
		Product:  product,
		Version:  version,
		Platform: runtime.GOOS + "-" + runtime.GOARCH,
	}
}
