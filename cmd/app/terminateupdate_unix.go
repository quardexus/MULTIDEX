// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"log"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const updateTerminationPollInterval = 50 * time.Millisecond

type updateProcessKey struct {
	pid    int
	startA int64
	startB int64
}

type trackedUnixUpdateTree struct {
	root updateProcessIdentity
}

var trackedUnixUpdateTrees sync.Map // map[*exec.Cmd]*trackedUnixUpdateTree

// trackUpdateProcessTree captures the replacement before cmd.Wait can reap it.
// Platform implementations turn that unreused child PID into a stable identity:
// a pidfd on Linux and PID+kernel start time on Darwin.
func trackUpdateProcessTree(cmd *exec.Cmd, expectedImage string, notBefore time.Time) bool {
	if err := trackUnixUpdateProcessTree(cmd, expectedImage, notBefore); err != nil {
		log.Printf("Cannot track replacement process identity: %v", err)
		return false
	}
	return true
}

// trackUnixUpdateProcessTree retains the first capture error for callers that
// need diagnostics. A second capture cannot explain a failed first attempt.
func trackUnixUpdateProcessTree(cmd *exec.Cmd, expectedImage string, notBefore time.Time) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("missing replacement process")
	}
	root, err := captureUpdateRootProcess(cmd.Process.Pid, expectedImage, notBefore)
	if err != nil {
		return err
	}
	tree := &trackedUnixUpdateTree{root: root}
	if _, loaded := trackedUnixUpdateTrees.LoadOrStore(cmd, tree); loaded {
		closeUpdateProcessIdentity(root)
		return errors.New("replacement process identity was already tracked")
	}
	return nil
}

func releaseUpdateProcessTree(cmd *exec.Cmd) {
	if value, ok := trackedUnixUpdateTrees.LoadAndDelete(cmd); ok {
		closeUpdateProcessIdentity(value.(*trackedUnixUpdateTree).root)
	}
}

// terminateUpdateProcess terminates only identities proven to belong to the
// replacement's dedicated session/tree. It deliberately has no numeric-PID or
// negative-process-group fallback: after identity loss those numbers may refer
// to an unrelated process. A caller must not roll files back unless this returns
// nil, because an error means the old tree could not be proven gone.
func terminateUpdateProcess(cmd *exec.Cmd, _ <-chan error, grace time.Duration) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("missing replacement process")
	}
	value, ok := trackedUnixUpdateTrees.LoadAndDelete(cmd)
	if !ok {
		return errors.New("replacement process identity was not tracked")
	}
	tree := value.(*trackedUnixUpdateTree)
	identities := []updateProcessIdentity{tree.root}
	defer func() {
		for _, identity := range identities {
			closeUpdateProcessIdentity(identity)
		}
	}()

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	discovered, err := captureUpdateProcessTree(tree.root)
	recordErr(wrapUpdateTerminationError("scan replacement process tree", err))
	identities, _ = mergeUpdateProcessIdentities(identities, discovered)

	if stopped := runUpdateTerminationPhase(
		tree.root,
		&identities,
		syscall.SIGTERM,
		grace,
		recordErr,
	); stopped {
		return firstErr
	}

	if stopped := runUpdateTerminationPhase(
		tree.root,
		&identities,
		syscall.SIGKILL,
		5*time.Second,
		recordErr,
	); !stopped {
		recordErr(errors.New("replacement process tree remained alive after SIGKILL"))
	}
	return firstErr
}

// runUpdateTerminationPhase repeatedly rescans while the root can still create
// children. New exact identities receive the phase signal immediately. Success
// requires both every captured identity to be gone and one clean empty rescan.
func runUpdateTerminationPhase(
	root updateProcessIdentity,
	identities *[]updateProcessIdentity,
	signal syscall.Signal,
	timeout time.Duration,
	recordErr func(error),
) bool {
	signalUpdateProcessIdentities(*identities, root, signal, recordErr)
	if timeout < 0 {
		timeout = 0
	}
	deadline := time.Now().Add(timeout)

	for {
		// Establish that all identities known before the scan are gone first.
		// Only then can the following clean scan prove that none of them forked
		// a last child immediately before exiting.
		alive := anyUpdateProcessIdentityAlive(*identities, recordErr)
		discovered, scanErr := captureUpdateProcessTree(root)
		if scanErr != nil {
			recordErr(fmt.Errorf("scan replacement process tree: %w", scanErr))
		}
		var added []updateProcessIdentity
		*identities, added = mergeUpdateProcessIdentities(*identities, discovered)
		if len(added) > 0 {
			signalUpdateProcessIdentities(added, root, signal, recordErr)
		}

		if !alive && scanErr == nil && len(added) == 0 {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(updateTerminationPollInterval)
	}
}

func signalUpdateProcessIdentities(
	identities []updateProcessIdentity,
	root updateProcessIdentity,
	signal syscall.Signal,
	recordErr func(error),
) {
	rootKey := updateProcessIdentityKey(root)
	// Descendants first, then the root, so an ordinary shutdown gets a chance to
	// stop spawning work before its session leader disappears.
	for pass := 0; pass < 2; pass++ {
		for i := len(identities) - 1; i >= 0; i-- {
			identity := identities[i]
			isRoot := updateProcessIdentityKey(identity) == rootKey
			if (pass == 0 && isRoot) || (pass == 1 && !isRoot) {
				continue
			}
			alive, err := updateProcessIdentityAlive(identity)
			if err != nil {
				recordErr(fmt.Errorf("check replacement process %d: %w", updateProcessIdentityPID(identity), err))
				continue
			}
			if !alive {
				continue
			}
			if err := signalUpdateProcessIdentity(identity, signal); err != nil {
				recordErr(fmt.Errorf("signal replacement process %d: %w", updateProcessIdentityPID(identity), err))
			}
		}
	}
}

func anyUpdateProcessIdentityAlive(identities []updateProcessIdentity, recordErr func(error)) bool {
	anyAlive := false
	for _, identity := range identities {
		alive, err := updateProcessIdentityAlive(identity)
		if err != nil {
			recordErr(fmt.Errorf("check replacement process %d: %w", updateProcessIdentityPID(identity), err))
			// Identity uncertainty is fail-closed: rollback is unsafe until the
			// process is proven gone.
			anyAlive = true
			continue
		}
		anyAlive = anyAlive || alive
	}
	return anyAlive
}

func mergeUpdateProcessIdentities(first, second []updateProcessIdentity) ([]updateProcessIdentity, []updateProcessIdentity) {
	seen := make(map[updateProcessKey]struct{}, len(first)+len(second))
	result := make([]updateProcessIdentity, 0, len(first)+len(second))
	for _, identity := range first {
		key := updateProcessIdentityKey(identity)
		if _, exists := seen[key]; exists {
			closeUpdateProcessIdentity(identity)
			continue
		}
		seen[key] = struct{}{}
		result = append(result, identity)
	}
	added := make([]updateProcessIdentity, 0, len(second))
	for _, identity := range second {
		key := updateProcessIdentityKey(identity)
		if _, exists := seen[key]; exists {
			closeUpdateProcessIdentity(identity)
			continue
		}
		seen[key] = struct{}{}
		result = append(result, identity)
		added = append(added, identity)
	}
	return result, added
}

func wrapUpdateTerminationError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}
