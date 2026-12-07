// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

// waitAgyTerminalExit is called only after a terminal result event: a nonempty
// SUCCESS, or an explicit AGY failure that stays a failure while its AGY_ERROR
// diagnostic reaches stderr. The grace period lets the native CLI flush its
// store and exit normally; it never decides whether generation finished, and
// a failed result is never turned into success here. A stalled shutdown is confined
// to this invocation's existing process-tree guard, not other native sessions.
func waitAgyTerminalExit(ctx context.Context, launch agentLaunch, cancel context.CancelFunc, releaseGuard func()) error {
	_, err := waitAgyTerminalExitWithin(ctx, launch, cancel, releaseGuard, agentCommandStopTimeout)
	return err
}

// agyNativeExitGrace is the shutdown grace of a native AGY conversation. AGY
// still flushes its conversation store after the terminal result (changelog
// 1.1.24 and 1.1.28); cutting that short can lose the turn the next resume
// needs. It is a variable only so tests can shorten it.
var agyNativeExitGrace = 20 * time.Second

// Both exec.Cmd.Wait and the Windows launcher close StdoutPipe after exit.
// Calling Wait while its reader still runs can discard a trailing event or
// manufacture a read error on an otherwise clean refusal. Keep the existing
// shutdown grace active, but drain stdout before reaping a natural exit.
func waitAgyTerminalOutputWithin(ctx context.Context, launch agentLaunch, cancel context.CancelFunc, releaseGuard func(), grace time.Duration, stdout io.Closer, drained <-chan struct{}) (bool, error) {
	stop := func() {
		cancel()
		// Stop or an expired grace must also release a reader whose pipe is
		// held by a descendant. Its raw-stream error forbids automatic retry.
		_ = stdout.Close()
	}
	return waitAgyTerminalExitWithin(ctx, agyDrainedLaunch{agentLaunch: launch, drained: drained}, stop, releaseGuard, grace)
}

type agyDrainedLaunch struct {
	agentLaunch
	drained <-chan struct{}
}

func (launch agyDrainedLaunch) Wait() error {
	<-launch.drained
	return launch.agentLaunch.Wait()
}

// waitAgyTerminalExitWithin is waitAgyTerminalExit with an explicit grace. It
// also reports whether Multidex stopped the process instead of the process
// exiting on its own: after the grace, or because the caller canceled.
func waitAgyTerminalExitWithin(ctx context.Context, launch agentLaunch, cancel context.CancelFunc, releaseGuard func(), grace time.Duration) (stopped bool, _ error) {
	defer func() {
		cancel()
		releaseGuard()
	}()
	waited := make(chan error, 1)
	go func() { waited <- cliStageError("process-wait", launch.Wait()) }()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-waited:
		return false, err
	case <-ctx.Done():
		cancel()
		releaseGuard()
		return true, <-waited // caller cancellation is checked by execCLI
	case <-timer.C:
		// Preserve a natural exit failure already reported at the boundary.
		select {
		case err := <-waited:
			return false, err
		default:
		}
		// Wait may already have reaped the root but still be draining pipes
		// inherited by descendants. Preserve that native exit status instead
		// of mistaking it for our own post-result termination.
		killErr := launch.Kill()
		cancel()
		releaseGuard()
		err := <-waited
		if errors.Is(killErr, os.ErrProcessDone) {
			return false, err
		}
		if killErr != nil {
			return true, errors.Join(cliStageError("cleanup", killErr), err)
		}
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, context.Canceled) {
			return true, err
		}
		// Only our post-result termination is tolerated. execCLI still checks
		// the caller's context, and the parser already rejected error status,
		// an absent result or empty response before reaching this function.
		return true, nil
	}
}
