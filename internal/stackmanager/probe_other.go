// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
//go:build !windows

package stackmanager

import (
	"os/exec"
	"path/filepath"
	"syscall"
)

func configureProbeProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
func desktopToolDirectories() []string {
	dirs := append(commonToolDirectories(), "/Applications/CMake.app/Contents/bin")
	for _, pattern := range []string{"/usr/lib/jvm/*/bin", "/Library/Java/JavaVirtualMachines/*/Contents/Home/bin", "/opt/homebrew/opt/*/bin"} {
		matches, _ := filepath.Glob(pattern)
		dirs = append(dirs, matches...)
	}
	return dirs
}

func persistentEnvironmentValues(name string) []string { return nil }
