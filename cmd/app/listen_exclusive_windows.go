// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"context"
	"encoding/binary"
	"net"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// Winsock permits a specific-address listener to coexist with another
// process's wildcard listener unless SO_EXCLUSIVEADDRUSE is set. That is not
// safe for *.localhost module origins: the kernel may deliver a frame and its
// one-time capability to the wildcard owner instead of this process.
func listenHTTP(network, address string) (net.Listener, error) {
	config := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var optionErr error
		if err := raw.Control(func(fd uintptr) {
			optionErr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, -5, 1) // SO_EXCLUSIVEADDRUSE
		}); err != nil {
			return err
		}
		return optionErr
	}}
	return config.Listen(context.Background(), network, address)
}

// listenerRouteUncontended closes a Winsock ambiguity that bind and
// SO_EXCLUSIVEADDRUSE alone do not close: a new loopback-specific socket may
// coexist with an older wildcard socket owned by another process. In that
// state Chromium's *.localhost connection can be delivered to either server.
// Accept a selected port only when the OS listener table contains exactly our
// relevant loopback listener and no wildcard peer for the same address family.
func listenerRouteUncontended(network string, port int) bool {
	const checks = 8
	for range checks {
		count, ok := relevantTCPListenerCount(network, port)
		if ok && count == 1 {
			return true
		}
		if ok && count > 1 {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func relevantTCPListenerCount(network string, port int) (int, bool) {
	const (
		afINET                  = 2
		afINET6                 = 23
		tcpTableOwnerPIDListen  = 3
		errorInsufficientBuffer = 122
		maxTableBytes           = 16 << 20
	)
	af := uintptr(afINET)
	rowSize := 24
	localAddrOffset := 4
	localPortOffset := 8
	localAddrSize := 4
	if network == "tcp6" {
		af = afINET6
		rowSize = 56
		localAddrOffset = 0
		localPortOffset = 20
		localAddrSize = 16
	} else if network != "tcp4" {
		return 0, false
	}

	var size uint32
	result, _, _ := getExtendedTCPTable.Call(
		0,
		uintptr(unsafe.Pointer(&size)),
		0,
		af,
		tcpTableOwnerPIDListen,
		0,
	)
	if result != errorInsufficientBuffer && result != 0 {
		return 0, false
	}
	if size < 4 || size > maxTableBytes {
		return 0, false
	}

	for range 3 {
		table := make([]byte, size)
		result, _, _ = getExtendedTCPTable.Call(
			uintptr(unsafe.Pointer(&table[0])),
			uintptr(unsafe.Pointer(&size)),
			0,
			af,
			tcpTableOwnerPIDListen,
			0,
		)
		if result == errorInsufficientBuffer {
			if size < 4 || size > maxTableBytes {
				return 0, false
			}
			continue
		}
		if result != 0 || len(table) < 4 {
			return 0, false
		}
		rows := int(binary.LittleEndian.Uint32(table[:4]))
		if rows < 0 || rows > (len(table)-4)/rowSize {
			return 0, false
		}
		count := 0
		for index := range rows {
			row := table[4+index*rowSize : 4+(index+1)*rowSize]
			if int(binary.BigEndian.Uint16(row[localPortOffset:localPortOffset+2])) != port {
				continue
			}
			address := row[localAddrOffset : localAddrOffset+localAddrSize]
			wildcard := true
			for _, value := range address {
				wildcard = wildcard && value == 0
			}
			loopback := false
			if network == "tcp4" {
				loopback = address[0] == 127 && address[1] == 0 && address[2] == 0 && address[3] == 1
			} else {
				loopback = address[15] == 1
				for _, value := range address[:15] {
					loopback = loopback && value == 0
				}
			}
			if wildcard || loopback {
				count++
			}
		}
		return count, true
	}
	return 0, false
}
