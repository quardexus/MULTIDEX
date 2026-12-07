// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package selfupdate

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

var ErrUpdateInProgress = errors.New("another update is already running for this installation")

func updateLockPath(target string) (string, error) {
	dir, err := ArtifactDirectory(target)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "."+filepath.Base(target)+".update.lock"), nil
}

func legacyUpdateLockPath(target string) (string, error) {
	target, err := canonicalAbsolutePath(target)
	if err != nil {
		return "", err
	}
	path := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".update.lock")
	if err := ValidateLegacyArtifactPath(target, path, ArtifactUpdateLock); err != nil {
		return "", err
	}
	return path, nil
}

// AcquireUpdateLock serializes updaters of one installation through an OS
// lock (a byte-range lock on Windows, flock on POSIX) held on a small file in
// the portable update directory. The lock state serializes, never the file's
// presence: a releasing holder unlinks the name (see Close) so an idle
// installation carries no leftover lock file. Acquisition must therefore
// tolerate name churn — it can lock a file whose name a finishing holder
// just unlinked — which it detects by re-resolving the name, and retries.
func AcquireUpdateLock(target string) (*UpdateLock, error) {
	lock, err := acquirePortableUpdateLock(target)
	if err != nil {
		return nil, err
	}
	legacy, err := acquireLegacyUpdateLock(target)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	lock.legacy = legacy
	return lock, nil
}

// acquirePortableUpdateLock acquires only the current portable namespace. The
// legacy hand-off path uses this after it has retained and locked the exact
// v0.6.65 file handle that existed before watchdog acceptance; trying to open
// that name again would fail after the old process has unlinked it.
func acquirePortableUpdateLock(target string) (*UpdateLock, error) {
	path, err := updateLockPath(target)
	if err != nil {
		return nil, err
	}
	if err := ValidateArtifactPath(target, path, ArtifactUpdateLock); err != nil {
		return nil, err
	}
	defer func() { _ = RemoveArtifactDirectoryIfEmpty(target) }()
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		// A finishing holder is allowed to remove an empty update directory.
		// Re-prepare it on every attempt so losing that bounded race between
		// directory validation and lock-file open cannot break the next update.
		if _, err := PrepareArtifactDirectory(target); err != nil {
			lastErr = err
			if attempt < 7 && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if attempt > 0 {
			// Windows keeps a just-unlinked name visible (delete pending)
			// until the previous holder's handle drains; opening it fails
			// transiently during that window.
			time.Sleep(25 * time.Millisecond)
		}
		lock, err := acquireUpdateLockOnce(path)
		if errors.Is(err, ErrUpdateInProgress) {
			return nil, err
		}
		if err != nil {
			lastErr = err
			continue
		}
		if lock.holdsNamedFile() {
			return lock, nil
		}
		// Locked a corpse: the name was unlinked (and possibly recreated by
		// a third updater) between open and lock. The name may be someone
		// else's live lock now, so release without touching it.
		_ = lock.release()
		lastErr = ErrUpdateInProgress
	}
	return nil, lastErr
}

// captureLegacyUpdateLock opens the exact existing v0.6.65 target-adjacent
// lock without trying to acquire it. Cleanup calls this before waiting for the
// watchdog's acceptance marker, because v0.6.65 unlinks the name while closing
// the transaction. The retained handle remains a verifiable reference to that
// file even after the directory entry disappears.
func captureLegacyUpdateLock(target string) (*UpdateLock, error) {
	path, err := legacyUpdateLockPath(target)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			time.Sleep(25 * time.Millisecond)
		}
		named, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !named.Mode().IsRegular() || named.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("legacy update lock is not a plain file")
		}
		lock, exists, err := openExistingUpdateLockHandle(path)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, nil
		}
		held, statErr := lock.file.Stat()
		if statErr == nil && os.SameFile(named, held) {
			return lock, nil
		}
		_ = closeUpdateLockHandle(lock)
	}
	return nil, ErrUpdateInProgress
}

// waitCapturedUpdateLock waits for the old holder to release the byte-range
// lock through the already-open handle. No target-adjacent file is created,
// restored or rewritten as part of this proof.
func waitCapturedUpdateLock(lock *UpdateLock, timeout time.Duration) error {
	if lock == nil || lock.file == nil {
		return errors.New("legacy update lock handle is unavailable")
	}
	deadline := time.Now().Add(timeout)
	for {
		err := tryAcquireUpdateLockHandle(lock)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrUpdateInProgress) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// acquireLegacyUpdateLock opens the v0.6.65 target-adjacent lock only when
// that name already exists. It never creates, unlinks or rewrites the legacy
// file. Name churn is handled like the portable lock so an unlinked corpse is
// never mistaken for ownership of the active legacy namespace.
func acquireLegacyUpdateLock(target string) (*UpdateLock, error) {
	path, err := legacyUpdateLockPath(target)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			time.Sleep(25 * time.Millisecond)
		}
		lock, exists, err := acquireExistingUpdateLockOnce(path)
		if !exists {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if lock.holdsNamedFile() {
			return lock, nil
		}
		_ = lock.release()
	}
	return nil, ErrUpdateInProgress
}

// OwnsLegacyLock reports whether this update transaction also owns the
// existing v0.6.65 target-adjacent namespace. Callers must require this before
// mutating legacy .old, health, helper, plan or staged-update artifacts.
func (l *UpdateLock) OwnsLegacyLock() bool {
	return l != nil && l.legacy != nil && l.legacy.file != nil
}

// holdsNamedFile reports whether the lock file's name still resolves to the
// very file this lock holds.
func (l *UpdateLock) holdsNamedFile() bool {
	if l == nil || l.file == nil {
		return false
	}
	held, err := l.file.Stat()
	if err != nil {
		return false
	}
	named, err := os.Stat(l.path)
	if err != nil {
		return false
	}
	return os.SameFile(held, named)
}

// Close unlinks the lock file and only then releases the lock: while the
// exclusive lock is held no in-protocol acquirer can recreate the name, so a
// concurrent one either creates a fresh file after the unlink or notices it
// locked an unlinked corpse and retries. The unlink is skipped when the name
// already belongs to a newer holder's file.
func (l *UpdateLock) Close() error {
	if l == nil {
		return nil
	}
	var result error
	portableDir := ""
	if l.file != nil {
		portableDir = filepath.Dir(l.path)
		if l.holdsNamedFile() {
			_ = os.Remove(l.path)
		}
		result = l.release()
	}
	legacy := l.legacy
	l.legacy = nil
	if legacy != nil && legacy.file != nil {
		// The legacy name belongs to the previous release's protocol. Retain it
		// unchanged and release only the OS lock acquired on its existing file.
		result = errors.Join(result, legacy.release())
	}
	if portableDir != "" {
		// This is deliberately best-effort. A non-empty directory belongs to an
		// incomplete or concurrent transaction; an empty one is not persistent
		// runtime state and should disappear with the final lock file.
		_ = removeArtifactDirectoryPathIfEmpty(portableDir)
	}
	return result
}
