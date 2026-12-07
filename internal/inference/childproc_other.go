//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func configureAgentCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func configureAgyCommand(cmd *exec.Cmd) {
	configureAgentCommand(cmd)
}

type unixAgentCommandGuard struct {
	process *os.Process
}

func attachAgentCommandProcess(process *os.Process) (agentCommandGuard, error) {
	return &unixAgentCommandGuard{process: process}, nil
}

func (g *unixAgentCommandGuard) terminateAndWait(_ time.Duration) error {
	err := syscall.Kill(-g.process.Pid, syscall.SIGKILL)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func (g *unixAgentCommandGuard) close() error {
	return nil
}
