// SPDX-License-Identifier: BSD-3-Clause
//go:build !windows

package webview

import "github.com/quardexus/multidex/internal/nativedrag"

const nativeDragSupported = false

func nativeDragSample(WebView, float64, float64) (nativedrag.Sample, bool) {
	return nativedrag.Sample{}, false
}
