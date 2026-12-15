// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package enginewindow hosts the built-in AI engine relay page in a webview
// subprocess. It is shared by cmd/app and cmd/enginetest so the watchdog and
// window setup exist exactly once; cmd/server must NOT import it (webview is
// CGO and desktop-only).
package enginewindow

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	neturl "net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/engineprofile"
	webview "github.com/quardexus/multidex/internal/webview"
)

// Run hosts url in a webview window until the parent Multidex disappears.
// Windows uses the spawner's STARTUPINFO/SW_HIDE. Cocoa and GTK suppress native
// presentation during creation, so the background engine never flashes a window.
// MULTIDEX_ENGINE_WINDOW=visible enables the diagnostic window on every platform.
// requireLoopback refuses non-local urls (the app enforces it; the
// diagnostic harness does not).
func Run(url, title, userDataFolder string, requireLoopback bool) {
	if requireLoopback && !loopbackEngineURL(url) {
		log.Fatalf("builtin engine host: refusing non-loopback url %q", url)
	}
	w := webview.NewWithOptions(webview.Options{
		Debug:          false,
		UserDataFolder: userDataFolder,
		Hidden:         runtime.GOOS != "windows" && os.Getenv("MULTIDEX_ENGINE_WINDOW") != "visible",
	})
	if w == nil {
		log.Fatalf("builtin engine host: failed to create webview window")
	}
	defer w.Destroy()
	if parsed, err := neturl.Parse(url); err == nil && parsed.Query().Get("debug_f32") == "1" {
		// Diagnostic-only compatibility probe. Hide shader-f16 before the page
		// creates its worker so the embedded engine follows its real no-f16 path.
		w.Init(`(() => {
  const gpu = navigator.gpu;
  if (!gpu || gpu.__multidexDebugF32) return;
  const requestAdapter = gpu.requestAdapter.bind(gpu);
  const debugRequestAdapter = async options => {
    const adapter = await requestAdapter(options);
    if (!adapter) return adapter;
    const features = adapter.features;
    const filtered = {
      has: feature => feature === 'shader-f16' ? false : features.has(feature),
      values: function* () { for (const value of features.values()) if (value !== 'shader-f16') yield value; },
      keys: function* () { for (const value of features.values()) if (value !== 'shader-f16') yield value; },
      entries: function* () { for (const value of features.values()) if (value !== 'shader-f16') yield [value, value]; },
      forEach: callback => { for (const value of features.values()) if (value !== 'shader-f16') callback(value, value); },
      [Symbol.iterator]: function* () { for (const value of features.values()) if (value !== 'shader-f16') yield value; },
    };
    return new Proxy(adapter, {
      get(target, property) {
        if (property === 'features') return filtered;
        const value = Reflect.get(target, property, target);
        return typeof value === 'function' ? value.bind(target) : value;
      },
    });
  };
  const debugGpu = new Proxy(gpu, {
    get(target, property) {
      if (property === 'requestAdapter') return debugRequestAdapter;
      if (property === '__multidexDebugF32') return true;
      const value = Reflect.get(target, property, target);
      return typeof value === 'function' ? value.bind(target) : value;
    },
  });
  Object.defineProperty(navigator, 'gpu', { configurable: true, value: debugGpu });
})();`)
		log.Printf("builtin engine diagnostic mode: shader-f16 hidden; forcing webgpu-f32 selection")
	}
	w.SetTitle(title)
	w.SetSize(420, 260, webview.HintNone)
	w.Navigate(url)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Serialise Dispatch with the end of Run so neither the pipe reader nor
	// the parent watchdog can dispatch through a destroyed native WebView.
	var lifetimeMu sync.Mutex
	requestClose := func(reason string) {
		lifetimeMu.Lock()
		defer lifetimeMu.Unlock()
		if ctx.Err() == nil {
			log.Printf("builtin engine window: %s; closing native event loop", reason)
			w.Dispatch(func() { w.Terminate() })
		}
	}
	if os.Getenv(engineprofile.LifetimePipeEnv) == "1" {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			requestClose("parent lifetime pipe closed")
		}()
	}

	// Watchdog: once the parent is gone, a hidden engine must not linger
	// holding GPU memory (see watchParent).
	go func() {
		ticker := time.NewTicker(parentProbeInterval)
		defer ticker.Stop()
		watchParent(ctx, &http.Client{Timeout: parentProbeTimeout}, parentProbeURL(url), ticker.C, requestClose)
	}()

	w.Run()
	log.Printf("builtin engine window: native event loop ended")
	lifetimeMu.Lock()
	cancel()
	lifetimeMu.Unlock()
}

// loopbackEngineURL reports whether raw is the app's own relay page on
// 127.0.0.1. The prefix alone also matched "http://127.0.0.1:80@other.example/",
// whose user-info part hides another host.
func loopbackEngineURL(raw string) bool {
	if !strings.HasPrefix(raw, "http://127.0.0.1:") {
		return false
	}
	parsed, err := neturl.Parse(raw)
	return err == nil && parsed.Hostname() == "127.0.0.1"
}

const (
	parentProbeInterval = 10 * time.Second
	parentProbeTimeout  = 10 * time.Second
	parentProbeFailures = 3
)

// parentProbeURL is the watchdog request for a window URL: the same origin
// and query (the boot id naming the parent process) on /engine/info.
func parentProbeURL(windowURL string) string {
	infoURL := windowURL + "/engine/info"
	if u, err := neturl.Parse(windowURL); err == nil {
		probe := *u
		probe.Path = "/engine/info"
		infoURL = probe.String()
	}
	return infoURL
}

// watchParent probes the parent on every tick and asks the window to close
// after three consecutive failed probes. The probe keeps the boot id because
// the engine port is FIXED across app restarts: a plain reachability check
// would see a successor instance as a live parent forever, while the
// boot-gated /engine/info answers 410 to anyone but the process that spawned
// this window. Any reply but 200, a transport error or a timeout is a failed
// probe; one success resets the count. It returns when ctx ends.
func watchParent(ctx context.Context, client *http.Client, infoURL string, ticks <-chan time.Time, requestClose func(reason string)) {
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, infoURL, nil)
		if err != nil {
			requestClose("invalid parent watchdog URL")
			return
		}
		resp, err := client.Do(req)
		lastFailure := ""
		if err == nil {
			alive := resp.StatusCode == http.StatusOK
			statusCode := resp.StatusCode
			resp.Body.Close()
			if alive {
				failures = 0
				continue
			}
			lastFailure = fmt.Sprintf("status %d", statusCode)
		} else {
			lastFailure = err.Error()
		}
		failures++
		if failures >= parentProbeFailures {
			log.Printf("builtin engine window: parent gone (%d failed probes, last=%s), shutting down", failures, lastFailure)
			requestClose("parent watchdog failed three consecutive probes")
			return
		}
	}
}
