// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/quardexus/multidex/internal/appbus"
)

var errModuleLaunchValidation = errors.New("module launch validation failed")

// moduleOperationCoordinator serializes mutations of one module alias without
// turning a multi-package queue into a global lock. Entries exist only while a
// holder or waiter references them, so arbitrary package names cannot grow the
// map forever.
type moduleOperationCoordinator struct {
	mu      sync.Mutex
	entries map[string]*moduleOperationEntry
}

type moduleOperationEntry struct {
	token chan struct{}
	refs  int
}

type moduleInstallExpectation struct {
	// Explicit delivery selection; empty preserves an existing selection or
	// uses the native host target for a first installation.
	executionTarget       string
	expectedPackageDigest string
	mustNotExist          bool
	requireRevision       bool
	activeRevision        string
	startAfterInstall     bool
	// Agent builds must not replace archived bytes under an existing version.
	requireUnusedVersion bool
	// Store discovery is an update workflow, never an implicit version rollback.
	// Enforced against the current installation under the per-app operation lock.
	requireNewerVersion bool
	// Explicit local history selection may restore an older API surface;
	// uploads and newly built packages retain the upgrade compatibility check.
	archivedActivation bool
	// accountAdmitted: the trust gate admitted this package only because the
	// alias is pinned to the Quardexus ID account its attestation names. The
	// locked install decides that again and refuses when it no longer holds
	// (the alias was removed or replaced meanwhile).
	accountAdmitted bool
}

func (s *Server) currentModuleRevision(ctx context.Context, name string) (string, bool, error) {
	_, release, err := s.moduleOps.acquire(ctx, name)
	if err != nil {
		return "", false, err
	}
	defer release()
	return s.currentModuleRevisionLocked(name)
}

func (s *Server) currentModuleRevisionLocked(name string) (string, bool, error) {
	installDir := filepath.Join(s.installedAppsDir(), name)
	if _, err := os.Stat(installDir); err != nil {
		if !os.IsNotExist(err) {
			return "", false, ClassifyStorageError(s.multistorAppsDir(), err)
		}
		// Source modules may be registered outside the managed install root. They
		// still own the alias, so a concurrently generated "new" app must not
		// replace their registry entry merely because no installed tree exists.
		if s.dexus != nil {
			if cfg, cfgErr := s.dexus.GetModuleConfig(name); cfgErr == nil {
				return "registered:" + cfg.Version, true, nil
			}
		}
		if storageErr := RequireStorageDir(s.multistorAppsDir()); storageErr != nil {
			return "", false, storageErr
		}
		return "", false, nil
	}
	revision, err := TreeRevision(installDir)
	if err != nil {
		return "", false, ClassifyStorageError(s.multistorAppsDir(), err)
	}
	return revision, true, nil
}

func (s *Server) checkInstallExpectationLocked(name string, expectation moduleInstallExpectation) error {
	if expectation.requireRevision && expectation.activeRevision == "" {
		return fmt.Errorf("app %q edit has no active revision; reload the current sources and retry", name)
	}
	if !expectation.mustNotExist && expectation.activeRevision == "" {
		return nil
	}
	revision, exists, err := s.currentModuleRevisionLocked(name)
	if err != nil {
		return err
	}
	if expectation.mustNotExist {
		if exists {
			return fmt.Errorf("app %q was installed while the agent was preparing it; choose a new name or edit the installed app", name)
		}
		return nil
	}
	if !exists || !strings.EqualFold(revision, expectation.activeRevision) {
		return fmt.Errorf("app %q changed while the agent was preparing its edit; reload the current sources and retry", name)
	}
	return nil
}

// acquire returns whether the caller had to queue and an idempotent release
// function. A cancelled request leaves the queue without mutating the module.
func (c *moduleOperationCoordinator) acquire(ctx context.Context, name string) (queued bool, release func(), err error) {
	if name == "" {
		return false, nil, fmt.Errorf("module operation requires an alias")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, nil, fmt.Errorf("wait for operation on %q: %w", name, err)
	}

	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*moduleOperationEntry)
	}
	entry := c.entries[name]
	if entry == nil {
		entry = &moduleOperationEntry{token: make(chan struct{}, 1)}
		entry.token <- struct{}{}
		c.entries[name] = entry
	}
	entry.refs++
	c.mu.Unlock()

	select {
	case <-entry.token:
	default:
		queued = true
		select {
		case <-entry.token:
		case <-ctx.Done():
			c.dropReference(name, entry)
			return true, nil, fmt.Errorf("wait for operation on %q: %w", name, ctx.Err())
		}
	}
	release = c.releaser(name, entry)
	// Cancellation may happen while waiting for the coordinator mutex, or
	// race with a released alias token. Do not admit a cancelled mutation.
	if err := ctx.Err(); err != nil {
		release()
		return queued, nil, fmt.Errorf("wait for operation on %q: %w", name, err)
	}
	return queued, release, nil
}

func (s *Server) startModuleContext(ctx context.Context, name string) (bool, error) {
	_, release, err := s.moduleOps.acquire(ctx, name)
	if err != nil {
		return false, err
	}
	defer release()
	s.revokeLaunchVerificationPass(name)
	claimed, err := s.ensureModuleVerified(name)
	if err != nil {
		return claimed, fmt.Errorf("%w: %w", errModuleLaunchValidation, err)
	}
	s.grantLaunchVerificationPass(name)
	if err := s.dexus.StartModule(name); err != nil {
		s.revokeLaunchVerificationPass(name)
		return claimed, err
	}
	return claimed, nil
}

// ensureModuleRunningContext joins an existing start under the same alias
// lifecycle lock used by install/stop. Concurrent timers must not issue a
// second StartModule or mistake its already-starting result for a failure.
func (s *Server) ensureModuleRunningContext(ctx context.Context, name string) error {
	_, err := s.ensureModuleRunningValidatedContext(ctx, name, nil)
	return err
}

// The caller's authorization snapshot may expire while it queues behind an
// install/stop. Revalidate under the alias lock, without holding the bus gate
// across either that wait or module startup. Return the original bus error so
// identity/consent/schema diagnostics survive the lifecycle boundary unchanged.
func (s *Server) ensureModuleRunningValidatedContext(ctx context.Context, name string, revalidate func() *appbus.CallError) (*appbus.CallError, error) {
	// In-process bus embedders may provide their own native/frame transport.
	if s.dexus == nil {
		if revalidate != nil {
			return revalidate(), nil
		}
		return nil, nil
	}
	_, release, err := s.moduleOps.acquire(ctx, name)
	if err != nil {
		return nil, err
	}
	defer release()
	if revalidate != nil {
		if denied := revalidate(); denied != nil {
			return denied, nil
		}
	}
	for _, module := range s.dexus.ListModules() {
		if module.Name == name && (module.Status == "running" || module.Status == "starting") {
			return nil, nil
		}
	}
	s.revokeLaunchVerificationPass(name)
	if _, err := s.ensureModuleVerified(name); err != nil {
		return nil, fmt.Errorf("%w: %w", errModuleLaunchValidation, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if revalidate != nil {
		if denied := revalidate(); denied != nil {
			return denied, nil
		}
	}
	s.grantLaunchVerificationPass(name)
	if err := s.dexus.StartModule(name); err != nil {
		s.revokeLaunchVerificationPass(name)
		return nil, err
	}
	return nil, nil
}

func (s *Server) stopModuleContext(ctx context.Context, name string) error {
	_, release, err := s.moduleOps.acquire(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	s.revokeLaunchVerificationPass(name)
	err = s.dexus.StopModule(name)
	if err == nil {
		s.revokeFrameTokens(name)
		if s.appRegistry != nil {
			s.appRegistry.ClearFrameReady(name)
		}
	}
	return err
}

func (c *moduleOperationCoordinator) releaser(name string, entry *moduleOperationEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			entry.token <- struct{}{}
			c.dropReference(name, entry)
		})
	}
}

func (c *moduleOperationCoordinator) dropReference(name string, entry *moduleOperationEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.refs--
	if entry.refs == 0 && c.entries[name] == entry {
		delete(c.entries, name)
	}
}
