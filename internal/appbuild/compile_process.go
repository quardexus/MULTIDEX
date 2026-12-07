// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// A compiler owns a process tree (go, compile and link), not just its parent.
// Cancellation joins that tree before the candidate can be discarded.
func runCompilerCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	configureCompilerCommand(cmd)
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	stop, closeGuard, err := guardCompilerCommand(cmd.Process)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	defer closeGuard()
	if err := ctx.Err(); err != nil {
		_ = stop()
		_ = cmd.Wait()
		return err
	}
	if err := resumeCompilerCommand(cmd.Process); err != nil {
		_ = stop()
		_ = cmd.Wait()
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stopErr := stop()
		if stopErr != nil {
			_ = cmd.Process.Kill()
		}
		<-done
		return errors.Join(ctx.Err(), stopErr)
	}
}
