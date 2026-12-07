// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/quardexus/multidex/internal/hostlog"
)

func startDetachedDaemon(moduleArgs []string) (int, string, error) {
	executable, err := os.Executable()
	if err != nil {
		return 0, "", fmt.Errorf("resolve executable: %w", err)
	}
	workDir, err := os.Getwd()
	if err != nil {
		return 0, "", fmt.Errorf("resolve working directory: %w", err)
	}
	layout, err := resolvePortableRuntimeLayout(workDir)
	if err != nil {
		return 0, "", fmt.Errorf("resolve daemon log directory: %w", err)
	}
	logPath := filepath.Join(layout.Logs, "multidex-daemon.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, "", fmt.Errorf("prepare daemon log directory: %w", err)
	}
	// The child writes through the handle below without any size check. On
	// Windows a log still held by a running daemon cannot move; it keeps
	// growing until a later launch rotates it.
	_ = hostlog.RotateIfFull(logPath)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", fmt.Errorf("open daemon log: %w", err)
	}
	defer logFile.Close()
	args := append([]string{"--daemon-child"}, moduleArgs...)
	command := exec.Command(executable, args...)
	command.Dir = workDir
	command.Stdout = logFile
	command.Stderr = logFile
	configureDetachedDaemon(command)
	if err := command.Start(); err != nil {
		return 0, "", fmt.Errorf("start daemon: %w", err)
	}
	pid := command.Process.Pid
	if err := command.Process.Release(); err != nil {
		return 0, "", fmt.Errorf("release daemon process: %w", err)
	}
	return pid, logPath, nil
}
