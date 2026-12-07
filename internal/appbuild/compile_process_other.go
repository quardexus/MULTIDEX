//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func prepareGoBuildDirectory(_ context.Context, a Artifact) (string, func() error, error) {
	return a.TreeDir, func() error { return nil }, nil
}

func managedGoTempRoot() (string, error) { return os.TempDir(), nil }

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
