// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"errors"
	"golang.org/x/sys/windows"
)

// net.Listen wraps Winsock's WSAEADDRINUSE; syscall.EADDRINUSE is a
// different errno on Windows and cannot classify the actual bind result.
const httpAddressInUseErrno = windows.WSAEADDRINUSE

func isHTTPAddressInUse(err error) bool {
	return errors.Is(err, httpAddressInUseErrno)
}
