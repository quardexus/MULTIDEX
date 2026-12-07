// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build darwin

package main

import (
	"context"
	"net"
	"syscall"
)

// Darwin permits wildcard and specific-address listeners to share a port when
// both use SO_REUSEADDR (Go's default). Keep loopback module origins exclusive.
func listenHTTP(network, address string) (net.Listener, error) {
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optionErr error
		if err := raw.Control(func(fd uintptr) {
			optionErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 0)
		}); err != nil {
			return err
		}
		return optionErr
	}}
	return config.Listen(context.Background(), network, address)
}

func listenerRouteUncontended(_ string, _ int) bool { return true }
