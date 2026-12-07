// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// apply.go contains platform-neutral health, rollback-state and cleanup
// primitives shared by the POSIX watchdog and the detached Windows helper.
package selfupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HealthEnv names the environment variable through which the old process
// hands the new one the path of the health marker it must write.
const HealthEnv = "QUARDEXUS_UPDATE_HEALTH_FILE"

const (
	healthInfoSuffix     = ".info"
	healthAcceptedSuffix = ".accepted"
)

type HealthInfo struct {
	Version string `json:"version"`
	PID     int    `json:"pid"`
}

// CommittedError reports that a filesystem transition reached its intended
// on-disk state but the platform could not confirm its durability. This covers
// a failed directory sync on POSIX and a late MoveFileEx error on Windows.
// Callers must continue from the new state (including health-check or relaunch)
// while logging the reduced crash-durability guarantee; treating it as an
// uncommitted failure would execute the wrong recovery branch.
type CommittedError struct {
	Operation string
	Err       error
}

func (e *CommittedError) Error() string {
	return fmt.Sprintf("%s committed but durability confirmation failed: %v", e.Operation, e.Err)
}

func (e *CommittedError) Unwrap() error { return e.Err }

func IsCommittedError(err error) bool {
	var committed *CommittedError
	return errors.As(err, &committed)
}

// HealthMarkerPrefix is the single source of the health-marker file naming:
// reservation (cmd/app reserveHealthPath), validation (signalUpdateHealthy)
// and the startup sweep (CleanupArtifacts) must all agree on it.
func HealthMarkerPrefix(baseName string) string { return "." + baseName + ".health-" }

func HealthInfoPath(markerPath string) string { return markerPath + healthInfoSuffix }

func HealthAcceptedPath(markerPath string) string { return markerPath + healthAcceptedSuffix }

// WriteHealthReady preserves the original "ok" marker contract so an older
// watchdog can update to a newer binary. New watchdogs additionally validate
// the sidecar's version and PID before accepting the child.
func WriteHealthReady(path, version string, pid int) error {
	info, err := json.Marshal(HealthInfo{Version: version, PID: pid})
	if err != nil {
		return err
	}
	if err := writeNewHealthArtifact(HealthInfoPath(path), append(info, '\n')); err != nil {
		return fmt.Errorf("write update health details: %w", err)
	}
	if err := writeNewHealthArtifact(path, []byte("ok\n")); err != nil {
		_ = os.Remove(HealthInfoPath(path))
		return fmt.Errorf("write update health marker: %w", err)
	}
	return nil
}

// AcceptHealth transfers ownership of the rollback backup from the old
// watchdog to the healthy child. A separate marker keeps the ready marker
// backward-compatible with already released versions.
func AcceptHealth(path string) error {
	return writeNewHealthArtifact(HealthAcceptedPath(path), []byte("accepted\n"))
}

// writeNewHealthArtifact never follows or overwrites a pre-planted pathname.
// The protected update directory authenticates the OS user; exclusive create
// turns any same-name race into a failed hand-off and retained rollback image.
func writeNewHealthArtifact(path string, data []byte) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
		if !keep || err != nil {
			_ = os.Remove(path)
		}
	}()
	if _, err = file.Write(data); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	keep = true
	return nil
}

// WaitHealth blocks until the new process writes "ok" into the marker file,
// exits prematurely, or the timeout passes.
func WaitHealth(path string, exitCh <-chan error, timeout time.Duration) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case err := <-exitCh:
			if err == nil {
				return errors.New("new process exited before health confirmation")
			}
			return fmt.Errorf("new process exited before health confirmation: %w", err)
		case <-ticker.C:
			if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) == "ok" {
				return nil
			}
		case <-timer.C:
			return errors.New("health confirmation timed out")
		}
	}
}

// WaitVerifiedHealth waits for the backward-compatible ready marker, verifies
// that it came from the exact child/version just launched, then keeps watching
// the process for a short stability window before accepting it.
func WaitVerifiedHealth(path string, exitCh <-chan error, timeout, stability time.Duration, expectedVersion string, expectedPID int) error {
	if err := WaitHealth(path, exitCh, timeout); err != nil {
		return err
	}
	data, err := os.ReadFile(HealthInfoPath(path))
	if err != nil {
		return fmt.Errorf("read update health details: %w", err)
	}
	var info HealthInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return fmt.Errorf("parse update health details: %w", err)
	}
	if info.Version != expectedVersion || info.PID != expectedPID {
		return fmt.Errorf("health details identify version %q pid %d, want version %q pid %d", info.Version, info.PID, expectedVersion, expectedPID)
	}
	if stability <= 0 {
		return nil
	}
	timer := time.NewTimer(stability)
	defer timer.Stop()
	select {
	case err, ok := <-exitCh:
		if !ok || err == nil {
			return errors.New("new process exited during health stability check")
		}
		return fmt.Errorf("new process exited during health stability check: %w", err)
	case <-timer.C:
		return nil
	}
}

// CleanupBackup deletes the ".old" image after the exact update child has seen
// its watchdog's acceptance marker. A normal launch must never call this on
// its own: the watchdog may have crashed before it could roll back. The update
// lock guards each individual attempt instead of the whole retry window, so
// waiting minutes for the exited parent to release the image never makes a
// user-initiated update refuse on a lock this sweep owns. The caller must
// therefore not already hold the lock.
func CleanupBackup(target string) {
	backup, err := BackupPath(target)
	if err != nil {
		return
	}
	cleanupBackupAt(target, backup, false)
}

func cleanupBackupAt(target, backup string, requireLegacyLock bool) {
	deadline := time.Now().Add(90 * time.Second)
	for {
		if lock, lockErr := AcquireUpdateLock(target); lockErr == nil {
			if requireLegacyLock && !lock.OwnsLegacyLock() {
				_ = lock.Close()
				return
			}
			err := os.Remove(backup)
			_ = lock.Close()
			if err == nil || errors.Is(err, os.ErrNotExist) {
				return
			}
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(3 * time.Second)
	}
}

// cleanupV066PortableBackupAt recognizes the one rollback path emitted by
// v0.6.66 before BackupPath moved the final image beside the executable. The
// caller supplies this path only after the exact protected health hand-off was
// accepted; ordinary startup cleanup has no authority to call it.
func cleanupV066PortableBackupAt(target, backup string) {
	target, err := canonicalAbsolutePath(target)
	if err != nil {
		return
	}
	dir, err := ArtifactDirectory(target)
	if err != nil {
		return
	}
	expected := filepath.Join(dir, filepath.Base(target)+".old")
	if !pathsEqual(backup, expected) {
		return
	}
	info, err := os.Lstat(expected)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || isArtifactReparsePoint(info) {
		return
	}
	cleanupBackupAt(target, expected, false)
}

// CleanupArtifacts sweeps stale staged downloads and health markers from the
// portable update directory. Only an explicitly accepted update child removes the
// rollback backup; a normal launch retains it for recovery or the next swap.
// The per-install lock file needs no sweeping: updates are serialized by its
// OS byte-range/flock state, never by its presence, and the releasing holder
// unlinks it (UpdateLock.Close) — including this function's own lock below.
// Fresh files are spared by a modification-time guard so a download running
// in another instance is never touched. Call from a goroutine at startup; an
// accepted child's backup removal retries for up to 90 seconds.
func CleanupArtifacts(target, healthPath string) {
	CleanupArtifactsWithAcceptedHook(target, healthPath, nil)
}

// CleanupArtifactsWithAcceptedHook serializes a small durable state hand-off
// after this exact update transaction is accepted and before its acceptance
// proof is removed. A hook failure retains every update artifact so the next
// launch can retry without guessing whether rollback authority changed.
func CleanupArtifactsWithAcceptedHook(target, healthPath string, onAccepted func() error) {
	target, err := canonicalAbsolutePath(target)
	if err != nil {
		return
	}
	dir, exists, err := ExistingArtifactDirectory(target)
	if err != nil {
		return
	}
	if !exists {
		// A normal launch is inspection-only: cleanup must not create an empty
		// update namespace. The one exception is a child completing the already
		// released v0.6.65 adjacent hand-off; it needs a portable lock while it
		// removes those bounded legacy artifacts.
		if strings.TrimSpace(healthPath) == "" {
			legacyLock, lockErr := legacyUpdateLockPath(target)
			if lockErr != nil {
				return
			}
			info, statErr := os.Lstat(legacyLock)
			legacyLockExists := statErr == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0
			if !legacyLockExists {
				return
			}
		} else {
			legacyHealth := filepath.Clean(healthPath)
			if ValidateLegacyArtifactPath(target, legacyHealth, ArtifactHealth) != nil {
				return
			}
		}
		dir, err = PrepareArtifactDirectory(target)
		if err != nil {
			return
		}
	}
	defer func() { _ = RemoveArtifactDirectoryIfEmpty(target) }()
	base := filepath.Base(target)
	updateChild := healthPath != ""
	legacyUpdateChild := false
	var legacyProof *UpdateLock
	legacyProofLocked := false
	defer func() {
		if legacyProof == nil {
			return
		}
		if legacyProofLocked {
			_ = legacyProof.release()
		} else {
			_ = closeUpdateLockHandle(legacyProof)
		}
	}()
	if updateChild {
		// The child of an in-flight update must never remove the only rollback
		// image. Wait for the old watchdog to accept this exact child first.
		healthPath = filepath.Clean(healthPath)
		if validateErr := ValidateArtifactPath(target, healthPath, ArtifactHealth); validateErr != nil {
			if legacyErr := ValidateLegacyArtifactPath(target, healthPath, ArtifactHealth); legacyErr != nil {
				return
			}
			legacyUpdateChild = true
			// v0.6.65 removes this name while closing its transaction. Retain
			// the exact existing handle before waiting for acceptance so cleanup
			// can wait for and prove release without recreating an adjacent file.
			legacyProof, err = captureLegacyUpdateLock(target)
			if err != nil || legacyProof == nil {
				return
			}
		}
		deadline := time.Now().Add(3 * time.Minute)
		accepted := false
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(HealthAcceptedPath(healthPath)); err == nil &&
				strings.TrimSpace(string(data)) == "accepted" {
				accepted = true
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if !accepted {
			return
		}
		if onAccepted != nil {
			if err := onAccepted(); err != nil {
				return
			}
		}
		if legacyUpdateChild {
			if err := waitCapturedUpdateLock(legacyProof, 90*time.Second); err != nil {
				return
			}
			legacyProofLocked = true
		}
	}

	// Cleanup mutates the same portable update state as the updater. A normal
	// parallel launch must not unlink .old while another process still owns the
	// update transaction. The accepted child waits briefly for its parent to
	// release ownership; an unrelated launch simply leaves cleanup for later.
	var cleanupLock *UpdateLock
	deadline := time.Now()
	if updateChild {
		deadline = deadline.Add(90 * time.Second)
	}
	for {
		var lock *UpdateLock
		var err error
		if legacyUpdateChild {
			lock, err = acquirePortableUpdateLock(target)
		} else {
			lock, err = AcquireUpdateLock(target)
		}
		if err == nil {
			cleanupLock = lock
			break
		}
		if !errors.Is(err, ErrUpdateInProgress) || !updateChild || time.Now().After(deadline) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	if legacyUpdateChild {
		cleanupLock.legacy = legacyProof
		legacyProof = nil
		legacyProofLocked = false
	}
	defer cleanupLock.Close()
	acceptedV066PortableBackup := ""
	if updateChild && !legacyUpdateChild {
		// v0.6.66 used the same protected portable health namespace as this
		// release, but placed its final rollback image at <runtime/update>/<base>.old.
		// Presence of that exact ordinary file, combined with the already-proven
		// acceptance marker above, is the complete cross-version cleanup authority.
		candidate := filepath.Join(dir, base+".old")
		info, statErr := os.Lstat(candidate)
		switch {
		case statErr == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 && !isArtifactReparsePoint(info):
			acceptedV066PortableBackup = candidate
		case errors.Is(statErr, os.ErrNotExist):
			// Current transactions keep only the adjacent backup.
		case statErr != nil:
			return
		default:
			// An exact-name directory, symlink or reparse point is not a v0.6.66
			// rollback image. Retain the health proof and fail closed.
			return
		}
	}

	stale := time.Now().Add(-10 * time.Minute)
	sweepStaleUpdateFiles(target, dir, base, stale, false)
	// Existing v0.6.65 files are changed only while its exact target-adjacent
	// lock is also held. If no legacy lock file exists, the new release leaves
	// all adjacent artifacts untouched rather than creating authority there.
	if cleanupLock.OwnsLegacyLock() {
		sweepStaleUpdateFiles(target, filepath.Dir(target), base, stale, true)
		if legacyUpdateChild {
			sweepCompletedLegacyHelperFiles(target, filepath.Dir(target), base)
		}
	}
	if updateChild {
		if !legacyUpdateChild || cleanupLock.OwnsLegacyLock() {
			_ = os.Remove(healthPath)
			_ = os.Remove(HealthInfoPath(healthPath))
			_ = os.Remove(HealthAcceptedPath(healthPath))
		}
	}
	// Everything above is bounded by a few filesystem calls, so holding the
	// lock across it costs a concurrent updater nothing. Removing the backup
	// is not: it retries for up to 90 seconds while the exited parent's image
	// drains, and CleanupBackup re-takes the lock per attempt instead.
	var retainedLegacyProof *UpdateLock
	if legacyUpdateChild {
		retainedLegacyProof = cleanupLock.legacy
		cleanupLock.legacy = nil
	}
	_ = cleanupLock.Close()
	if updateChild {
		if legacyUpdateChild {
			cleanupLegacyBackupAt(target, target+".old", retainedLegacyProof)
		} else {
			CleanupBackup(target)
			if acceptedV066PortableBackup != "" {
				cleanupV066PortableBackupAt(target, acceptedV066PortableBackup)
			}
		}
	}
}

// cleanupLegacyBackupAt retains the already-acquired v0.6.65 handle as proof
// while retrying deletion of the exact rollback image. Each attempt separately
// takes the portable lock, so a transient image handle does not monopolize the
// current update namespace for the full retry window.
func cleanupLegacyBackupAt(target, backup string, legacyProof *UpdateLock) {
	if legacyProof == nil || legacyProof.file == nil {
		return
	}
	defer legacyProof.release()
	if ValidateLegacyArtifactPath(target, backup, ArtifactBackup) != nil {
		return
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		if lock, lockErr := acquirePortableUpdateLock(target); lockErr == nil {
			err := os.Remove(backup)
			_ = lock.Close()
			if err == nil || errors.Is(err, os.ErrNotExist) {
				return
			}
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(3 * time.Second)
	}
}

func sweepStaleUpdateFiles(target, dir, base string, stale time.Time, legacy bool) {
	for _, pattern := range []string{"." + base + ".update-*", "." + base + ".backup-copy-*", HealthMarkerPrefix(base) + "*"} {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, match := range matches {
			info, err := os.Lstat(match)
			if err == nil && info.Mode().IsRegular() && info.ModTime().Before(stale) &&
				validCleanupArtifact(target, match, legacy) {
				_ = os.Remove(match)
			}
		}
	}
}

// sweepCompletedLegacyHelperFiles removes only the two bounded helper artifact
// classes after the exact accepted v0.6.65 transaction has released its lock.
// They cannot be left for a later stale sweep: after this hand-off the legacy
// lock name is gone, so a later launch deliberately has no adjacent authority.
func sweepCompletedLegacyHelperFiles(target, dir, base string) {
	for _, candidate := range []struct {
		pattern string
		kind    string
	}{
		{pattern: "." + base + ".update-helper-*.exe", kind: ArtifactUpdateHelper},
		{pattern: "." + base + ".update-plan-*.json", kind: ArtifactUpdatePlan},
	} {
		matches, _ := filepath.Glob(filepath.Join(dir, candidate.pattern))
		for _, match := range matches {
			info, err := os.Lstat(match)
			if err == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 &&
				ValidateLegacyArtifactPath(target, match, candidate.kind) == nil {
				_ = os.Remove(match)
			}
		}
	}
}

func validCleanupArtifact(target, path string, legacy bool) bool {
	validate := ValidateArtifactPath
	if legacy {
		validate = ValidateLegacyArtifactPath
	}
	base := filepath.Base(path)
	for _, kind := range []string{ArtifactUpdate, ArtifactUpdateHelper, ArtifactUpdatePlan, artifactBackupCopy} {
		if validate(target, path, kind) == nil {
			return true
		}
	}
	for _, suffix := range []string{"", healthInfoSuffix, healthAcceptedSuffix} {
		marker := path
		if suffix != "" {
			if !strings.HasSuffix(base, suffix) {
				continue
			}
			marker = strings.TrimSuffix(path, suffix)
		}
		if validate(target, marker, ArtifactHealth) == nil {
			return true
		}
	}
	return false
}
