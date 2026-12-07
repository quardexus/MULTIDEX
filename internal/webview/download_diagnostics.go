// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package webview

/*
#include <stdint.h>
#include "webview.h"
int32_t CgoWebViewSetDownloadCapture(webview_t owner, uint64_t generation);
*/
import "C"

import (
	"strconv"
	"sync"
)

// DownloadEvent contains copied native values. Path is host-only and must never
// become an arbitrary-path API. State -1 reports installation, -2 a dropped
// observation; otherwise values match COREWEBVIEW2_DOWNLOAD_STATE.
type DownloadEvent struct {
	Generation uint64
	Window     string
	ID         uint64
	State      int
	Reason     int
	Received   int64
	URI, Path  string
}

type downloadSink struct {
	generation uint64
	window     string
	emit       func(DownloadEvent)
}

var downloadSinks = struct {
	sync.Mutex
	values map[uintptr]downloadSink
}{values: make(map[uintptr]downloadSink)}

// SetDownloadCapture queues only native subscription work onto the UI thread.
// Generation is supplied by the diagnostic listener, with zero meaning off.
func SetDownloadCapture(view WebView, generation uint64, emit func(DownloadEvent)) {
	w, ok := view.(*webview)
	if !ok {
		return
	}
	key := uintptr(w.w)
	downloadSinks.Lock()
	if w.downloadClosed {
		downloadSinks.Unlock()
		return
	}
	sink := downloadSink{generation, strconv.FormatUint(uint64(uintptr(w.Window())), 16), emit}
	downloadSinks.values[key] = sink
	w.Dispatch(func() {
		downloadSinks.Lock()
		current, exists := downloadSinks.values[key]
		closed := w.downloadClosed
		downloadSinks.Unlock()
		if closed || !exists || current.generation != generation {
			return
		}
		result := C.CgoWebViewSetDownloadCapture(w.w, C.uint64_t(generation))
		if generation != 0 {
			deliverDownload(key, DownloadEvent{Generation: generation, State: -1, Reason: int(result)})
		}
	})
	downloadSinks.Unlock() // queue before Destroy can retire this owner
}

func stopDownloadCapture(w *webview) {
	downloadSinks.Lock()
	w.downloadClosed = true
	delete(downloadSinks.values, uintptr(w.w))
	downloadSinks.Unlock()
	C.CgoWebViewSetDownloadCapture(w.w, 0)
}

func deliverDownload(owner uintptr, event DownloadEvent) {
	downloadSinks.Lock()
	sink, ok := downloadSinks.values[owner]
	downloadSinks.Unlock()
	if ok && sink.generation != 0 && sink.generation == event.Generation && sink.emit != nil {
		event.Window = sink.window
		sink.emit(event)
	}
}

//export _webviewDownloadEventGoCallback
func _webviewDownloadEventGoCallback(owner C.uintptr_t, generation, id C.uint64_t, state, reason C.int, received C.int64_t, uri, path *C.char) {
	deliverDownload(uintptr(owner), DownloadEvent{Generation: uint64(generation), ID: uint64(id), State: int(state), Reason: int(reason), Received: int64(received), URI: C.GoString(uri), Path: C.GoString(path)})
}
