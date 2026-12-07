// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/portableruntime"
)

// processStarted separates what earlier runs left behind from this run's own
// temporary files.
var processStarted = time.Now()

// startupMaintenance holds cleanup back until the host has proved itself: its
// frontend (or headless readiness) reported in and any update hand-off was
// accepted. An update child that is never accepted deletes nothing.
type startupMaintenance struct {
	readyCh, acceptedCh     chan struct{}
	readyOnce, acceptedOnce sync.Once
}

func newStartupMaintenance(accepted bool) *startupMaintenance {
	m := &startupMaintenance{readyCh: make(chan struct{}), acceptedCh: make(chan struct{})}
	if accepted {
		m.accept()
	}
	return m
}

func (m *startupMaintenance) ready()  { m.readyOnce.Do(func() { close(m.readyCh) }) }
func (m *startupMaintenance) accept() { m.acceptedOnce.Do(func() { close(m.acceptedCh) }) }

// run calls cleanup once both signals arrived; it gives up when ctx ends first.
func (m *startupMaintenance) run(ctx context.Context, cleanup func(context.Context)) {
	for _, signal := range []<-chan struct{}{m.readyCh, m.acceptedCh} {
		select {
		case <-signal:
		case <-ctx.Done():
			return
		}
	}
	if ctx.Err() == nil {
		cleanup(ctx)
	}
}

type dataMaintainer interface{ StartDataMaintenance() }

// runStartupDataMaintenance removes what earlier runs of this installation
// left behind. The server's own pass runs on a goroutine Shutdown joins.
func runStartupDataMaintenance(ctx context.Context, tempDir string, start time.Time, server dataMaintainer) {
	server.StartDataMaintenance()
	result, err := portableruntime.SweepTemp(ctx, tempDir, start)
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Temp cleanup stopped: %v", err)
	}
	if result.Removed > 0 || result.Failed > 0 {
		log.Printf("Temp cleanup removed %d leftovers of earlier runs; %d could not be removed yet", result.Removed, result.Failed)
	}
	if result.Exhausted {
		log.Printf("Temp cleanup reached its budget; the next launch continues")
	}
}

// runPrivateStateRepair checks the permissions of existing private files once
// per installation and policy version; new files inherit them from their
// protected roots and need no pass (portableruntime.RepairPrivateState). It
// runs behind the same gate as the cleanup above, in the process that owns
// the installation, never on the way to the window.
func runPrivateStateRepair(ctx context.Context, layout portableRuntimeLayout) {
	result, err := portableruntime.RepairPrivateState(ctx, layout)
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Private data permission check stopped: %v", err)
	}
	if result.Current || (result.Visited == 0 && !result.Complete) {
		return
	}
	if result.Complete {
		log.Printf(
			"Private data permissions checked for policy %d: %d entries in this pass, %d repaired, %d could not be checked, %d links left alone",
			portableruntime.PrivateStatePolicyVersion, result.Visited, result.Repaired, result.Failed, result.Links,
		)
	} else {
		log.Printf("Private data permission check paused after %d entries (%d repaired); the next launch continues", result.Visited, result.Repaired)
	}
	if result.FirstFailure != "" {
		log.Printf("First private data permission failure: %s", result.FirstFailure)
	}
}
