// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package selfupdate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// LegacyHelperCleanup is an opaque, one-generation cleanup capability for the
// exact v0.6.65 helper path inherited by its child. It retains the existing
// target-adjacent lock handle before the old helper can unlink that name. New
// releases never create or restore the legacy lock file.
type LegacyHelperCleanup struct {
	target string
	helper string
	proof  *UpdateLock
	locked bool
}

// CaptureLegacyHelperCleanup validates the exact inherited helper path and
// opens the existing v0.6.65 lock without acquiring it. A nil result means no
// legacy authority existed at capture time; callers must leave adjacent files
// untouched in that case. A non-nil result must always be closed.
func CaptureLegacyHelperCleanup(target, helper string) (*LegacyHelperCleanup, error) {
	target, err := canonicalAbsolutePath(target)
	if err != nil {
		return nil, err
	}
	helper, err = canonicalAbsolutePath(helper)
	if err != nil {
		return nil, err
	}
	if err := ValidateLegacyArtifactPath(target, helper, ArtifactUpdateHelper); err != nil {
		return nil, err
	}
	helperInfo, err := os.Lstat(helper)
	if err != nil {
		return nil, fmt.Errorf("inspect legacy update helper: %w", err)
	}
	if !helperInfo.Mode().IsRegular() || helperInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("legacy update helper is not a direct regular file")
	}
	proof, err := captureLegacyUpdateLock(target)
	if err != nil {
		return nil, err
	}
	if proof == nil {
		return nil, nil
	}
	return &LegacyHelperCleanup{target: target, helper: helper, proof: proof}, nil
}

// CleanupAfterRelease waits through the retained handle, then removes the
// exact inherited helper and any other syntactically valid completed v0.6.65
// helper/plan files. It serializes each retry with the portable update lock;
// the retained proof itself never depends on the deleted legacy file name.
func (cleanup *LegacyHelperCleanup) CleanupAfterRelease(timeout time.Duration) error {
	if cleanup == nil || cleanup.proof == nil || cleanup.proof.file == nil {
		return errors.New("legacy helper cleanup proof is unavailable")
	}
	if timeout <= 0 {
		return errors.New("legacy helper cleanup timeout must be positive")
	}
	if cleanup.locked {
		return errors.New("legacy helper cleanup was already started")
	}
	if err := waitCapturedUpdateLock(cleanup.proof, timeout); err != nil {
		return fmt.Errorf("wait for legacy update release: %w", err)
	}
	cleanup.locked = true
	deadline := time.Now().Add(timeout)

	for {
		lock, lockErr := acquirePortableUpdateLock(cleanup.target)
		if lockErr == nil {
			sweepCompletedLegacyHelperFiles(cleanup.target, filepath.Dir(cleanup.target), filepath.Base(cleanup.target))
			helperInfo, statErr := os.Lstat(cleanup.helper)
			_ = lock.Close()
			if errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
			if statErr != nil {
				return fmt.Errorf("inspect legacy update helper after cleanup: %w", statErr)
			}
			if !helperInfo.Mode().IsRegular() || helperInfo.Mode()&os.ModeSymlink != 0 {
				return errors.New("legacy update helper changed into a non-regular file")
			}
		} else if !errors.Is(lockErr, ErrUpdateInProgress) {
			return fmt.Errorf("acquire portable update cleanup lock: %w", lockErr)
		}
		if time.Now().After(deadline) {
			return errors.New("timed out removing legacy update helper")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// Close releases the retained handle. It never removes or recreates the
// target-adjacent lock name.
func (cleanup *LegacyHelperCleanup) Close() error {
	if cleanup == nil || cleanup.proof == nil {
		return nil
	}
	proof := cleanup.proof
	cleanup.proof = nil
	if cleanup.locked {
		cleanup.locked = false
		return proof.release()
	}
	return closeUpdateLockHandle(proof)
}
