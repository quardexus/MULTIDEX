// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"errors"
	"log"
	"path/filepath"
	"sync"

	"github.com/quardexus/multidex/internal/appbuild"
)

// The server owns one finite startup pass. Opening an artifact workspace for a
// tool or an edit conversation never starts another background migration.
type appBuildMigration struct {
	mu         sync.Mutex
	cancelFunc context.CancelFunc
	done       chan struct{}
	closed     bool
}

func (m *appBuildMigration) start(run func(context.Context)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.done != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancelFunc, m.done = cancel, make(chan struct{})
	done := m.done
	go func() {
		defer close(done)
		defer cancel()
		run(ctx)
	}()
}

func (m *appBuildMigration) cancel() {
	m.mu.Lock()
	m.closed = true
	cancel := m.cancelFunc
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *appBuildMigration) wait() {
	m.mu.Lock()
	done := m.done
	m.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (s *Server) startAppBuildMigration() {
	if s.securityDir == "" {
		return
	}
	root := filepath.Join(s.securityDir, "app-builds")
	s.appBuildMigration.start(func(ctx context.Context) {
		runAppBuildMigration(ctx, root)
	})
}

func runAppBuildMigration(ctx context.Context, root string) {
	workspace, err := appbuild.OpenContext(ctx, root)
	if err == nil {
		err = workspace.Migrate(ctx, func(ref string, err error) {
			log.Printf("App source migration retained artifact %q: %v", ref, err)
		})
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("App source migration could not finish: %v", err)
	}
}
