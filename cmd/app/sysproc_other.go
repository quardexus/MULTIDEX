//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import "syscall"

// updaterRelaunchSysProcAttr detaches the relaunched application instance into its
// own session during a self-update, so the replacement survives the old
// process exiting.
func updaterRelaunchSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
