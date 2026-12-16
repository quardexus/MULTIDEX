// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package webview

/*
#cgo CFLAGS: -I${SRCDIR}/libs/webview/include
#cgo CXXFLAGS: -I${SRCDIR}/libs/webview/include -DWEBVIEW_STATIC

#cgo linux openbsd freebsd netbsd CXXFLAGS: -DWEBVIEW_GTK -std=c++11
#cgo linux openbsd freebsd netbsd LDFLAGS: -ldl
#cgo linux pkg-config: gtk+-3.0 webkit2gtk-4.1
#cgo openbsd freebsd netbsd pkg-config: gtk+-3.0 webkit2gtk-4.0

#cgo darwin CXXFLAGS: -DWEBVIEW_COCOA -std=c++11 -fblocks
#cgo darwin LDFLAGS: -framework WebKit -ldl

#cgo windows CXXFLAGS: -DWEBVIEW_EDGE -std=c++14 -I${SRCDIR}/libs/mswebview2/include
#cgo windows LDFLAGS: -static -ladvapi32 -lole32 -lshell32 -lshlwapi -luser32 -lversion

#include "webview.h"

#include <stdlib.h>
#include <stdint.h>

void CgoWebViewDispatch(webview_t w, uintptr_t arg);
void CgoWebViewBind(webview_t w, const char *name, uintptr_t index);
void CgoWebViewUnbind(webview_t w, const char *name);
int CgoWebViewAvailable(void);
webview_t CgoWebViewCreateWithUserDataFolder(int debug, void *window, const char *user_data_folder, int hidden);
*/
import "C"
import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"runtime"
	"sync"
	"unsafe"
)

func init() {
	// Ensure that main.main is called from the main thread
	runtime.LockOSThread()
}

// Hints are used to configure window sizing and resizing
type Hint int

const (
	// Width and height are default size
	HintNone = C.WEBVIEW_HINT_NONE

	// Window size can not be changed by a user
	HintFixed = C.WEBVIEW_HINT_FIXED

	// Width and height are minimum bounds
	HintMin = C.WEBVIEW_HINT_MIN

	// Width and height are maximum bounds
	HintMax = C.WEBVIEW_HINT_MAX
)

type WebView interface {

	// Run runs the main loop until it's terminated. After this function exits -
	// you must destroy the webview.
	Run()

	// Terminate stops the main loop. It is safe to call this function from
	// a background thread.
	Terminate()

	// Dispatch posts a function to be executed on the main thread. You normally
	// do not need to call this function, unless you want to tweak the native
	// window.
	Dispatch(f func())

	// Destroy destroys a webview and closes the native window.
	Destroy()

	// Window returns a native window handle pointer. When using GTK backend the
	// pointer is GtkWindow pointer, when using Cocoa backend the pointer is
	// NSWindow pointer, when using Win32 backend the pointer is HWND pointer.
	Window() unsafe.Pointer

	// SetTitle updates the title of the native window. Must be called from the UI
	// thread.
	SetTitle(title string)

	// SetSize updates native window size. See Hint constants.
	SetSize(w int, h int, hint Hint)

	// Navigate navigates webview to the given URL. URL may be a properly encoded data.
	// URI. Examples:
	// w.Navigate("https://github.com/webview/webview")
	// w.Navigate("data:text/html,%3Ch1%3EHello%3C%2Fh1%3E")
	// w.Navigate("data:text/html;base64,PGgxPkhlbGxvPC9oMT4=")
	Navigate(url string)

	// SetHtml sets the webview HTML directly.
	// Example: w.SetHtml(w, "<h1>Hello</h1>");
	SetHtml(html string)

	// Init injects JavaScript code at the initialization of the new page. Every
	// time the webview will open a the new page - this initialization code will
	// be executed. It is guaranteed that code is executed before window.onload.
	Init(js string)

	// Eval evaluates arbitrary JavaScript code. Evaluation happens asynchronously,
	// also the result of the expression is ignored. Use RPC bindings if you want
	// to receive notifications about the results of the evaluation.
	Eval(js string)

	// Bind binds a callback function so that it will appear under the given name
	// as a global JavaScript function. Internally it uses webview_init().
	// Callback receives a request string and a user-provided argument pointer.
	// Request string is a JSON array of all the arguments passed to the
	// JavaScript function.
	//
	// f must be a function
	// f must return either value and error or just error
	Bind(name string, f interface{}) error

	// Removes a callback that was previously set by Bind.
	Unbind(name string) error
}

// Options configures a WebView instance. UserDataFolder is passed directly to
// WebView2 on Windows; an empty value preserves the pinned upstream default.
// Other platforms ignore UserDataFolder.
type Options struct {
	Debug          bool
	Window         unsafe.Pointer
	UserDataFolder string
	// Hidden keeps an owned Cocoa/GTK window unshown from creation. Use it
	// for a dedicated background process; Cocoa also suppresses Dock activation.
	// Windows visibility remains controlled by the spawning STARTUPINFO.
	Hidden bool
}

// ProcessFailedKind identifies the WebView2 child process failure category.
// Values match COREWEBVIEW2_PROCESS_FAILED_KIND.
type ProcessFailedKind int

const ProcessFailedKindUnavailable ProcessFailedKind = -1

const (
	ProcessFailedKindBrowserProcessExited ProcessFailedKind = iota
	ProcessFailedKindRenderProcessExited
	ProcessFailedKindRenderProcessUnresponsive
	ProcessFailedKindFrameRenderProcessExited
	ProcessFailedKindUtilityProcessExited
	ProcessFailedKindSandboxHelperProcessExited
	ProcessFailedKindGPUProcessExited
	ProcessFailedKindPPAPIPluginProcessExited
	ProcessFailedKindPPAPIBrokerProcessExited
	ProcessFailedKindUnknownProcessExited
)

func (kind ProcessFailedKind) String() string {
	switch kind {
	case ProcessFailedKindUnavailable:
		return "unavailable"
	case ProcessFailedKindBrowserProcessExited:
		return "browser_process_exited"
	case ProcessFailedKindRenderProcessExited:
		return "render_process_exited"
	case ProcessFailedKindRenderProcessUnresponsive:
		return "render_process_unresponsive"
	case ProcessFailedKindFrameRenderProcessExited:
		return "frame_render_process_exited"
	case ProcessFailedKindUtilityProcessExited:
		return "utility_process_exited"
	case ProcessFailedKindSandboxHelperProcessExited:
		return "sandbox_helper_process_exited"
	case ProcessFailedKindGPUProcessExited:
		return "gpu_process_exited"
	case ProcessFailedKindPPAPIPluginProcessExited:
		return "ppapi_plugin_process_exited"
	case ProcessFailedKindPPAPIBrokerProcessExited:
		return "ppapi_broker_process_exited"
	case ProcessFailedKindUnknownProcessExited:
		return "unknown_process_exited"
	default:
		return "unknown"
	}
}

// ProcessFailedReason identifies the WebView2 process exit reason when the
// installed runtime exposes ICoreWebView2ProcessFailedEventArgs2.
// Values match COREWEBVIEW2_PROCESS_FAILED_REASON.
type ProcessFailedReason int

const ProcessFailedReasonUnavailable ProcessFailedReason = -1

const (
	ProcessFailedReasonUnexpected ProcessFailedReason = iota
	ProcessFailedReasonUnresponsive
	ProcessFailedReasonTerminated
	ProcessFailedReasonCrashed
	ProcessFailedReasonLaunchFailed
	ProcessFailedReasonOutOfMemory
)

func (reason ProcessFailedReason) String() string {
	switch reason {
	case ProcessFailedReasonUnavailable:
		return "unavailable"
	case ProcessFailedReasonUnexpected:
		return "unexpected"
	case ProcessFailedReasonUnresponsive:
		return "unresponsive"
	case ProcessFailedReasonTerminated:
		return "terminated"
	case ProcessFailedReasonCrashed:
		return "crashed"
	case ProcessFailedReasonLaunchFailed:
		return "launch_failed"
	case ProcessFailedReasonOutOfMemory:
		return "out_of_memory"
	default:
		return "unknown"
	}
}

// ProcessFailedRecovery records the recovery decision made by the native
// WebView2 bridge.
type ProcessFailedRecovery int

const (
	ProcessFailedRecoveryNone ProcessFailedRecovery = iota
	ProcessFailedRecoveryReloadScheduled
	ProcessFailedRecoveryReloadAlreadyPending
	ProcessFailedRecoveryReloadRateLimited
	ProcessFailedRecoveryReloadFailed
	ProcessFailedRecoveryBrowserRecreateRequired
)

func (recovery ProcessFailedRecovery) String() string {
	switch recovery {
	case ProcessFailedRecoveryNone:
		return "none"
	case ProcessFailedRecoveryReloadScheduled:
		return "reload_scheduled"
	case ProcessFailedRecoveryReloadAlreadyPending:
		return "reload_already_pending"
	case ProcessFailedRecoveryReloadRateLimited:
		return "reload_rate_limited"
	case ProcessFailedRecoveryReloadFailed:
		return "reload_failed"
	case ProcessFailedRecoveryBrowserRecreateRequired:
		return "browser_recreate_required_unrecovered"
	default:
		return "unknown"
	}
}

const processFailedExitCodeUnavailable = -1 << 31

// ProcessFailedEvent is the diagnostic payload reported by the native bridge.
type ProcessFailedEvent struct {
	Kind     ProcessFailedKind
	Reason   ProcessFailedReason
	ExitCode int
	Recovery ProcessFailedRecovery
}

func (event ProcessFailedEvent) String() string {
	exitCode := "unavailable"
	if event.ExitCode != processFailedExitCodeUnavailable {
		exitCode = fmt.Sprintf("%d", event.ExitCode)
	}
	return fmt.Sprintf(
		"kind=%s(%d) reason=%s(%d) exit_code=%s recovery=%s",
		event.Kind, int(event.Kind), event.Reason, int(event.Reason), exitCode, event.Recovery,
	)
}

func processFailedLogMessage(event ProcessFailedEvent) string {
	return "WebView2 process failed: " + event.String()
}

func processFailedInstallLogMessage(result int32) string {
	return fmt.Sprintf("WebView2 ProcessFailed handler installation failed: hresult=0x%08x", uint32(result))
}

type webview struct {
	w                     C.webview_t
	downloadClosed        bool           // protected by downloadSinks; native teardown is on UI thread
	packageDownloadHandle unsafe.Pointer // independently owned native token; UI thread only
}

var (
	m        sync.Mutex
	index    uintptr
	dispatch = map[uintptr]func(){}
	bindings = map[uintptr]func(id, req string) (interface{}, error){}
	// bindingNames lets Unbind release the Go closure Bind stored: without it
	// every Bind/Unbind cycle kept the closure (and whatever it captured)
	// reachable forever, and a stale native replay could still invoke it.
	bindingNames = map[bindingKey]uintptr{}
)

type bindingKey struct {
	window uintptr
	name   string
}

func releaseWindowBindings(window uintptr) {
	m.Lock()
	defer m.Unlock()
	for key, index := range bindingNames {
		if key.window == window {
			delete(bindings, index)
			delete(bindingNames, key)
		}
	}
}

func boolToInt(b bool) C.int {
	if b {
		return 1
	}
	return 0
}

// Available reports whether the platform's native WebView runtime can open a
// desktop window in the current session (WebView2 on Windows, GTK+display on
// Linux, WKWebView+WindowServer on macOS).
func Available() bool {
	return C.CgoWebViewAvailable() != 0
}

// New calls NewWindow to create a new window and a new webview instance. If debug
// is non-zero - developer tools will be enabled (if the platform supports them).
func New(debug bool) WebView { return NewWithOptions(Options{Debug: debug}) }

// NewWindow creates a new webview instance. If debug is non-zero - developer
// tools will be enabled (if the platform supports them). Window parameter can be
// a pointer to the native window handle. If it's non-null - then child WebView is
// embedded into the given parent window. Otherwise a new window is created.
// Depending on the platform, a GtkWindow, NSWindow or HWND pointer can be passed
// here.
func NewWindow(debug bool, window unsafe.Pointer) WebView {
	return NewWithOptions(Options{Debug: debug, Window: window})
}

// NewWithOptions creates a WebView with explicit native creation options.
func NewWithOptions(options Options) WebView {
	folder := C.CString(options.UserDataFolder)
	defer C.free(unsafe.Pointer(folder))
	handle := C.CgoWebViewCreateWithUserDataFolder(
		boolToInt(options.Debug), options.Window, folder, boolToInt(options.Hidden),
	)
	if handle == nil {
		return nil
	}
	return &webview{w: handle}
}

func (w *webview) Destroy() {
	if w.w == nil {
		return
	}
	ClearCloseHandler(w)
	releaseWindowBindings(uintptr(w.w))
	stopPackageDownloads(w)
	RemoveTray(w)
	stopDownloadCapture(w)
	nativeDownloadAllowances.revoke(uintptr(w.Window()), "")
	C.webview_destroy(w.w)
	w.w = nil
}

func (w *webview) Run() {
	C.webview_run(w.w)
}

func (w *webview) Terminate() {
	C.webview_terminate(w.w)
}

func (w *webview) Window() unsafe.Pointer {
	return C.webview_get_window(w.w)
}

func (w *webview) Navigate(url string) {
	s := C.CString(url)
	defer C.free(unsafe.Pointer(s))
	C.webview_navigate(w.w, s)
}

func (w *webview) SetHtml(html string) {
	s := C.CString(html)
	defer C.free(unsafe.Pointer(s))
	C.webview_set_html(w.w, s)
}

func (w *webview) SetTitle(title string) {
	s := C.CString(title)
	defer C.free(unsafe.Pointer(s))
	C.webview_set_title(w.w, s)
}

func (w *webview) SetSize(width int, height int, hint Hint) {
	C.webview_set_size(w.w, C.int(width), C.int(height), C.webview_hint_t(hint))
}

func (w *webview) Init(js string) {
	s := C.CString(js)
	defer C.free(unsafe.Pointer(s))
	C.webview_init(w.w, s)
}

func (w *webview) Eval(js string) {
	s := C.CString(js)
	defer C.free(unsafe.Pointer(s))
	C.webview_eval(w.w, s)
}

func reserveDispatch(f func()) uintptr {
	m.Lock()
	defer m.Unlock()
	for ; dispatch[index] != nil; index++ {
	}
	dispatch[index] = f
	return index
}
func takeDispatch(index uintptr) func() {
	m.Lock()
	defer m.Unlock()
	f := dispatch[index]
	delete(dispatch, index)
	return f
}
func (w *webview) Dispatch(f func()) {
	dispatchIndex := reserveDispatch(f)
	C.CgoWebViewDispatch(w.w, C.uintptr_t(dispatchIndex))
}

//export _webviewProcessFailedGoCallback
func _webviewProcessFailedGoCallback(_ C.webview_t, kind, reason, exitCode, recovery C.int) {
	event := ProcessFailedEvent{
		Kind:     ProcessFailedKind(kind),
		Reason:   ProcessFailedReason(reason),
		ExitCode: int(exitCode),
		Recovery: ProcessFailedRecovery(recovery),
	}
	log.Print(processFailedLogMessage(event))
}

//export _webviewProcessFailedInstallGoCallback
func _webviewProcessFailedInstallGoCallback(result C.int) {
	log.Print(processFailedInstallLogMessage(int32(result)))
}

//export _webviewPermissionRequestedGoCallback
func _webviewPermissionRequestedGoCallback(kind, userInitiated C.int, uri *C.char) {
	log.Print(permissionRequestedLogMessage(int(kind), int(userInitiated), C.GoString(uri)))
}

//export _webviewConsumeDownloadPermissionGoCallback
func _webviewConsumeDownloadPermissionGoCallback(window C.uintptr_t, uri *C.char) C.int {
	return boolToInt(nativeDownloadAllowances.consume(uintptr(window), permissionOrigin(C.GoString(uri))))
}

//export _webviewDownloadPermissionResultGoCallback
func _webviewDownloadPermissionResultGoCallback(result C.int) {
	log.Printf("WebView2 one-request download permission: hresult=0x%08x", uint32(result))
}

//export _webviewDispatchGoCallback
func _webviewDispatchGoCallback(index unsafe.Pointer) {
	if f := takeDispatch(uintptr(index)); f != nil {
		f()
	}
}

//export _webviewBindingGoCallback
func _webviewBindingGoCallback(w C.webview_t, id *C.char, req *C.char, index uintptr) {
	m.Lock()
	f := bindings[uintptr(index)]
	m.Unlock()
	jsString := func(v interface{}) string { b, _ := json.Marshal(v); return string(b) }
	if f == nil {
		// A replayed call for a name that was since unbound: answer it as an
		// error instead of dereferencing a released closure.
		cResult := C.CString(jsString("binding is no longer registered"))
		defer C.free(unsafe.Pointer(cResult))
		C.webview_return(w, id, C.int(-1), cResult)
		return
	}
	status, result := 0, ""
	if res, err := f(C.GoString(id), C.GoString(req)); err != nil {
		status = -1
		result = jsString(err.Error())
	} else if b, err := json.Marshal(res); err != nil {
		status = -1
		result = jsString(err.Error())
	} else {
		status = 0
		result = string(b)
	}
	s := C.CString(result)
	defer C.free(unsafe.Pointer(s))
	C.webview_return(w, id, C.int(status), s)
}

func (w *webview) Bind(name string, f interface{}) error {
	v := reflect.ValueOf(f)
	// f must be a function
	if v.Kind() != reflect.Func {
		return errors.New("only functions can be bound")
	}
	// f must return either value and error or just error
	if n := v.Type().NumOut(); n > 2 {
		return errors.New("function may only return a value or a value+error")
	}

	binding := func(id, req string) (interface{}, error) {
		raw := []json.RawMessage{}
		if err := json.Unmarshal([]byte(req), &raw); err != nil {
			return nil, err
		}

		isVariadic := v.Type().IsVariadic()
		numIn := v.Type().NumIn()
		if (isVariadic && len(raw) < numIn-1) || (!isVariadic && len(raw) != numIn) {
			return nil, errors.New("function arguments mismatch")
		}
		args := []reflect.Value{}
		for i := range raw {
			var arg reflect.Value
			if isVariadic && i >= numIn-1 {
				arg = reflect.New(v.Type().In(numIn - 1).Elem())
			} else {
				arg = reflect.New(v.Type().In(i))
			}
			if err := json.Unmarshal(raw[i], arg.Interface()); err != nil {
				return nil, err
			}
			args = append(args, arg.Elem())
		}
		errorType := reflect.TypeOf((*error)(nil)).Elem()
		res := v.Call(args)
		switch len(res) {
		case 0:
			// No results from the function, just return nil
			return nil, nil
		case 1:
			// One result may be a value, or an error
			if res[0].Type().Implements(errorType) {
				if res[0].Interface() != nil {
					return nil, res[0].Interface().(error)
				}
				return nil, nil
			}
			return res[0].Interface(), nil
		case 2:
			// Two results: first one is value, second is error
			if !res[1].Type().Implements(errorType) {
				return nil, errors.New("second return value must be an error")
			}
			if res[1].Interface() == nil {
				return res[0].Interface(), nil
			}
			return res[0].Interface(), res[1].Interface().(error)
		default:
			return nil, errors.New("unexpected number of return values")
		}
	}

	m.Lock()
	for ; bindings[index] != nil; index++ {
	}
	if previous, rebound := bindingNames[bindingKey{uintptr(w.w), name}]; rebound {
		// Rebinding a live name replaces its closure; the old slot must not
		// stay reachable behind the new one.
		delete(bindings, previous)
	}
	bindings[index] = binding
	bindingNames[bindingKey{uintptr(w.w), name}] = index
	bindingIndex := index
	m.Unlock()
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	C.CgoWebViewBind(w.w, cname, C.uintptr_t(bindingIndex))
	return nil
}

func (w *webview) Unbind(name string) error {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	C.CgoWebViewUnbind(w.w, cname)
	// The native side stops routing this name before CgoWebViewUnbind
	// returns; dropping the Go closure afterwards can never race a live call.
	// (glue.c's small binding_context stays allocated — freeing it would need
	// a name-keyed registry on the C side; the closure and its captures were
	// the unbounded part of the leak.)
	m.Lock()
	if idx, ok := bindingNames[bindingKey{uintptr(w.w), name}]; ok {
		delete(bindings, idx)
		delete(bindingNames, bindingKey{uintptr(w.w), name})
	}
	m.Unlock()
	return nil
}
