// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"errors"
	"log"
	"os"
	"sync"
	"time"
)

const agentCommandStopTimeout = 3 * time.Second

type agentCommandGuard interface {
	terminateAndWait(time.Duration) error
	close() error
}

// terminateGuardedProcess always closes the owner handle, even if the
// platform refused termination. A direct child kill is the last fallback.
func terminateGuardedProcess(guard agentCommandGuard, process *os.Process, timeout time.Duration) error {
	termination := guard.terminateAndWait(timeout)
	closed := guard.close()
	if termination != nil && process != nil {
		if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			termination = errors.Join(termination, err)
		}
	}
	return errors.Join(termination, closed)
}

// watchAgentCommand binds a spawned CLI process tree to its call context. A
// direct os.Process.Kill is not enough on Windows: command shims can leave a
// child holding stdout, which keeps the stream reader and the whole turn busy.
func watchAgentCommand(ctx context.Context, process *os.Process) (func(), error) {
	guard, err := attachAgentCommandProcess(process)
	if err != nil {
		return nil, err
	}

	release := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-ctx.Done():
			if err := terminateGuardedProcess(guard, process, agentCommandStopTimeout); err != nil {
				log.Printf("agent command cleanup: %v", err)
			}
		case <-release:
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			// If cleanup has explicitly canceled this invocation, join its
			// termination path. Making both channels ready would let select
			// choose ordinary release and leave a descendant alive on Unix.
			if ctx.Err() == nil {
				close(release)
			}
			<-watched
			if err := guard.close(); err != nil {
				log.Printf("agent guard close: %v", err)
			}
		})
	}, nil
}
