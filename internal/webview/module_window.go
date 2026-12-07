// SPDX-License-Identifier: BSD-3-Clause

package webview

/*
#define WEBVIEW_HEADER
#include "webview.h"
void CgoWebViewSetChildClose(webview_t, int);
int CgoWebViewPointerOutside(webview_t);
*/
import "C"
import (
	"errors"
	"sync"
)

var childCloseHandlers = struct {
	sync.Mutex
	items map[uintptr]func()
}{items: make(map[uintptr]func())}

// SetCloseHandler intercepts the owned window close on its UI thread. The
// callback MUST schedule destruction through another live window, never call
// Destroy or Terminate from inside the native close callback. No tray is added.
func SetCloseHandler(view WebView, callback func()) error {
	w, ok := view.(*webview)
	if !ok || w == nil || w.w == nil || callback == nil {
		return errors.New("close handler requires a live native window")
	}
	childCloseHandlers.Lock()
	childCloseHandlers.items[uintptr(w.w)] = callback
	childCloseHandlers.Unlock()
	C.CgoWebViewSetChildClose(w.w, 1)
	return nil
}
func ClearCloseHandler(view WebView) {
	w, ok := view.(*webview)
	if !ok || w == nil || w.w == nil {
		return
	}
	childCloseHandlers.Lock()
	_, found := childCloseHandlers.items[uintptr(w.w)]
	delete(childCloseHandlers.items, uintptr(w.w))
	childCloseHandlers.Unlock()
	if found {
		C.CgoWebViewSetChildClose(w.w, 0)
	}
}

//export _webviewChildCloseGoCallback
func _webviewChildCloseGoCallback(owner C.webview_t) {
	childCloseHandlers.Lock()
	callback := childCloseHandlers.items[uintptr(owner)]
	childCloseHandlers.Unlock()
	if callback != nil {
		callback()
	}
}

// PointerOutsideWindow checks the physical release against the entire native
// window (including its title bar), in OS screen coordinates. Browser CSS pixels
// and DPI scaling cannot falsely turn an in-window drop into a detach.
func PointerOutsideWindow(view WebView) bool {
	w, ok := view.(*webview)
	return ok && w != nil && w.w != nil && C.CgoWebViewPointerOutside(w.w) != 0
}
