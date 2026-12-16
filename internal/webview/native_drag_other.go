// SPDX-License-Identifier: BSD-3-Clause
//go:build !windows

package webview

import "github.com/quardexus/multidex/internal/nativedrag"

const nativeDragSupported = false

func nativeDragSample(WebView, float64, float64) (nativedrag.Sample, bool) {
	return nativedrag.Sample{}, false
}

// NativeDragSampleAt is unsupported on non-Windows platforms.
func NativeDragSampleAt(uintptr, float64, float64, int32, int32, bool, bool) (nativedrag.Sample, bool) {
	return nativedrag.Sample{}, false
}
