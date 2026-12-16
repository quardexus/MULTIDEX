// SPDX-License-Identifier: BSD-3-Clause
//go:build windows

package webview

/*
#include <stdint.h>
int mdx_native_drag_sample(void*,double*,double*,double*,double*,int*,int*,int*);
int mdx_native_drag_sample_at(uintptr_t,int,int,int,int,double*,double*,double*,double*,int*,int*,int*);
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

// NativeDragSampleAt evaluates real Win32 HWND visibility, ownership, Z-order
// occlusion (WindowFromPoint) and client coordinate normalization for a given
// screen point and button/Escape state without touching global OS pointer input.
func NativeDragSampleAt(window uintptr, width, height float64, screenX, screenY int32, downIn, escapeIn bool) (nativedrag.Sample, bool) {
	var x, y, sx, sy C.double
	var down, escape, hit C.int
	var d, e C.int
	if downIn {
		d = 1
	}
	if escapeIn {
		e = 1
	}
	if C.mdx_native_drag_sample_at(C.uintptr_t(window), C.int(screenX), C.int(screenY), d, e, &x, &y, &sx, &sy, &down, &escape, &hit) == 0 {
		return nativedrag.Sample{}, false
	}
	s := nativedrag.Sample{X: float64(x) * width, Y: float64(y) * height, ScreenX: float64(sx), ScreenY: float64(sy), Down: down != 0, Escape: escape != 0}
	if hit != 0 {
		s.Window = 1
	}
	return s, true
}
