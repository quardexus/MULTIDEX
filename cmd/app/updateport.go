// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

const updateHTTPPortEnv = "QUARDEXUS_UPDATE_HTTP_PORT"

// The existing parent watchdog still owns the total 120-second health limit.
// Port recovery uses at most 90 seconds of it and never selects a new origin.
const updateHTTPPortWait = 90 * time.Second

// Consume before any host descendants start. Absence is an explicit legacy
// handoff: 139 did not transmit its actual port, which cfg.Port cannot prove.
func consumeUpdateHTTPPort(updateChild bool) (int, error) {
	value, present := os.LookupEnv(updateHTTPPortEnv)
	_ = os.Unsetenv(updateHTTPPortEnv)
	if !present {
		return 0, nil
	}
	port, err := strconv.Atoi(value)
	if !updateChild || err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != value {
		return 0, fmt.Errorf("invalid managed HTTP port handoff")
	}
	return port, nil
}

func withUpdateHTTPPortEnv(env []string, port int) []string {
	prefix := strings.ToUpper(updateHTTPPortEnv) + "="
	out := make([]string, 0, len(env)+1)
	for _, value := range env {
		if !strings.HasPrefix(strings.ToUpper(value), prefix) {
			out = append(out, value)
		}
	}
	if port != 0 {
		out = append(out, updateHTTPPortEnv+"="+strconv.Itoa(port))
	}
	return out
}

// Snapshot only after the API has atomically excluded any further rebind.
func pinPendingUpdateHTTPPort(port int) error {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	if pending == nil {
		return nil
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("actual HTTP port is unavailable for managed restart")
	}
	pending.httpPort = port
	return nil
}

func reserveUpdateHTTPListener(ctx context.Context, host string, port int, timeout time.Duration) (net.Listener, int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return reserveUpdateHTTPListenerWith(ctx, host, port, timeout, func(host string, start, end int) (net.Listener, int, error) {
		return reserveHTTPListenerContext(ctx, host, start, end)
	})
}

func reserveUpdateHTTPListenerWith(ctx context.Context, host string, port int, timeout time.Duration,
	reserve func(string, int, int) (net.Listener, int, error)) (net.Listener, int, error) {
	if port < 1 || port > 65535 || timeout <= 0 {
		return nil, 0, fmt.Errorf("invalid managed HTTP reservation")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, fmt.Errorf("managed HTTP port %d not available before deadline (%v): %w", port, lastErr, err)
		}
		listener, selected, err := reserve(host, port, port)
		if err == nil {
			if listener == nil || selected != port {
				if listener != nil {
					_ = listener.Close()
				}
				return nil, 0, fmt.Errorf("managed HTTP reservation changed the requested port")
			}
			if ctx.Err() != nil {
				_ = listener.Close()
				return nil, 0, ctx.Err()
			}
			return listener, selected, nil
		}
		if !isHTTPAddressInUse(err) {
			return nil, 0, err
		}
		lastErr = err
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}
