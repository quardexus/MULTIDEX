// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package processguard

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// Run waits for cmd. A compiler starts further processes, so cancelling ends the
// whole tree before Run returns and its files can be removed.
func Run(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	configureCommand(cmd)
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	stop, closeGuard, err := guardCommand(cmd.Process)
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
	if err := resumeCommand(cmd.Process); err != nil {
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
