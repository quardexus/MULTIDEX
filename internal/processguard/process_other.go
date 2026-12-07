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

func configureCompilerCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func resumeCompilerCommand(*os.Process) error { return nil }

func guardCompilerCommand(process *os.Process) (func() error, func(), error) {
	stop := func() error {
		err := syscall.Kill(-process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	return stop, func() {}, nil
}
