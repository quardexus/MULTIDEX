// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"sync"
	"time"
)

const desktopExitGrace = 15 * time.Second

// Desktop shutdown must exist before constructing the WebView: its native
// constructor can block while the HTTP UI is already usable. The normal UI
// thread and the cancellation fallback compete for one shutdown owner. The
// fallback never dispatches to, destroys, or frees a possibly running WebView;
// it shuts down the host and exits this process after the normal verified
// update hand-off. The replacement still has to pass its own health checks.
type desktopShutdown struct {
	mu      sync.Mutex
	claimed bool
	done    chan struct{}
	code    int
	finish  func() int
}

func newDesktopShutdown(finish func() int) *desktopShutdown {
	return &desktopShutdown{done: make(chan struct{}), finish: finish}
}

func (d *desktopShutdown) complete(cleanup func()) (int, bool) {
	d.mu.Lock()
	if d.claimed {
		d.mu.Unlock()
		<-d.done
		return d.code, false
	}
	d.claimed = true
	d.mu.Unlock()
	if cleanup != nil {
		cleanup()
	}
	d.code = d.finish()
	close(d.done)
	return d.code, true
}

// completeApplication runs on the native UI thread after its event loop returns,
// or from the OS deferred termination callback. Acknowledgement may exit the
// process, so it follows both callback cleanup and the host/update hand-off.
func (d *desktopShutdown) completeApplication(cleanup, acknowledge func()) int {
	code, _ := d.complete(cleanup)
	if acknowledge != nil {
		acknowledge()
	}
	return code
}

func (d *desktopShutdown) watch(ctx context.Context, grace time.Duration, fallback func(int)) {
	select {
	case <-d.done:
		return
	case <-ctx.Done():
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-d.done:
		return
	case <-timer.C:
	}
	if code, owned := d.complete(nil); owned {
		fallback(code)
	}
}
