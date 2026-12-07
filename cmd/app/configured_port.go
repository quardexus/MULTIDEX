// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"runtime"
	"strconv"
	"time"
)

// configuredPortRebindWait is how long a normal start waits for its own
// configured port when nothing listens there any more. macOS binds the app
// listeners without SO_REUSEADDR (listen_exclusive_darwin.go), so for up to
// 2×MSL (30 s by default) after the previous instance exits, its port refuses
// a bind although it is free. Elsewhere such a port binds at once.
func configuredPortRebindWait() time.Duration {
	if runtime.GOOS == "darwin" {
		return 35 * time.Second
	}
	return 0
}

// reserveConfiguredHTTPListener reserves the configured app port for a normal
// start. A port held by a live listener falls back at once to the next ten
// ports; a port that only lingers after the previous instance is waited for
// (SRV-03): moving to another port also moves every module origin, whose
// browser storage is keyed by host and port. The configured diagnostic port is
// never taken as a fallback, or the debug listener could not open (seen on the
// 0.7.158 macOS lifecycle run, where the next port was the debug port).
func reserveConfiguredHTTPListener(ctx context.Context, host string, port, debugPort int) (net.Listener, int, error) {
	return reserveConfiguredHTTPListenerWith(ctx, host, port, debugPort, configuredPortRebindWait(),
		reserveHTTPListenerContext, loopbackPortAccepts)
}

func reserveConfiguredHTTPListenerWith(ctx context.Context, host string, port, debugPort int, rebindWait time.Duration,
	reserve func(context.Context, string, int, int) (net.Listener, int, error), accepts func(int) bool) (net.Listener, int, error) {
	if port <= 0 {
		return reserve(ctx, host, port, port+10)
	}
	listener, selected, err := reserve(ctx, host, port, port)
	if err == nil {
		return listener, selected, nil
	}
	if rebindWait > 0 && isHTTPAddressInUse(err) && !accepts(port) {
		log.Printf("Port %d is still held by the previous instance; waiting up to %s for it", port, rebindWait)
		waitCtx, cancel := context.WithTimeout(ctx, rebindWait)
		listener, selected, waitErr := reserveUpdateHTTPListenerWith(waitCtx, host, port, rebindWait,
			func(h string, start, end int) (net.Listener, int, error) { return reserve(waitCtx, h, start, end) })
		cancel()
		if waitErr == nil {
			return listener, selected, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, ctxErr
		}
		err = waitErr
	}
	lastErr := err
	for candidate := port + 1; candidate <= port+10 && candidate <= 65535; candidate++ {
		if candidate == debugPort {
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, ctxErr
		}
		listener, selected, err := reserve(ctx, host, candidate, candidate)
		if err == nil {
			return listener, selected, nil
		}
		lastErr = err
	}
	return nil, 0, fmt.Errorf("no port from %d to %d is available: %w", port, port+10, lastErr)
}

// loopbackPortAccepts reports whether anything accepts TCP connections on
// 127.0.0.1:port: a live listener, as opposed to a port that only lingers in
// TIME_WAIT after its owner exited.
func loopbackPortAccepts(port int) bool {
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
