// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows && !darwin

package main

import "net"

func listenHTTP(network, address string) (net.Listener, error) {
	return net.Listen(network, address)
}

func listenerRouteUncontended(_ string, _ int) bool {
	return true
}
