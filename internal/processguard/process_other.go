//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package processguard

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func resumeCommand(*os.Process) error { return nil }

func guardCommand(process *os.Process) (func() error, func(), error) {
	stop := func() error {
		err := syscall.Kill(-process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	return stop, func() {}, nil
}
