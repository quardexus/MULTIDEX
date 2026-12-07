// SPDX-License-Identifier: BSD-3-Clause
//go:build windows

package webview

/*
#include <stdint.h>
int mdx_native_drag_sample(void*,double*,double*,double*,double*,int*,int*,int*);
*/
import "C"
import "github.com/quardexus/multidex/internal/nativedrag"

const nativeDragSupported = true

func nativeDragSample(view WebView, width, height float64) (nativedrag.Sample, bool) {
	var x, y, sx, sy C.double
	var down, escape, hit C.int
	if C.mdx_native_drag_sample(view.Window(), &x, &y, &sx, &sy, &down, &escape, &hit) == 0 {
		return nativedrag.Sample{}, false
	}
	s := nativedrag.Sample{X: float64(x) * width, Y: float64(y) * height, ScreenX: float64(sx), ScreenY: float64(sy), Down: down != 0, Escape: escape != 0}
	if hit != 0 {
		s.Window = 1
	}
	return s, true
}
