// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

package inference

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

func isEngineAddressInUse(err error) bool { return errors.Is(err, syscall.EADDRINUSE) }

func configureEngineWindowProc(cmd *exec.Cmd, _ bool) error {
	configureAgentCommand(cmd)
	return nil
}

func resumeEngineWindowProcess(_ *exec.Cmd) error { return nil }

func configuredEngineWindowProfile(_ *exec.Cmd) string { return "" }

func waitEngineProfileRelease(_ string, _ <-chan struct{}, _ time.Duration) error { return nil }
