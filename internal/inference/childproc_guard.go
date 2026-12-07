// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"os"
	"sync"
	"time"
)

const agentCommandStopTimeout = 3 * time.Second

type agentCommandGuard interface {
	terminateAndWait(time.Duration) error
	close() error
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
			_ = guard.terminateAndWait(agentCommandStopTimeout)
			// KILL_ON_JOB_CLOSE is the final Windows backstop. On Unix close is
			// a no-op because terminateAndWait already signals the process group.
			_ = guard.close()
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
			_ = guard.close()
		})
	}, nil
}
