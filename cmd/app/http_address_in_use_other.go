// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

package main

import (
	"errors"
	"syscall"
)

const httpAddressInUseErrno = syscall.EADDRINUSE

func isHTTPAddressInUse(err error) bool {
	return errors.Is(err, httpAddressInUseErrno)
}
