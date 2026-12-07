// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build darwin

package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// BundleUpdate is a single-owner transaction. The signed application directory
// is never edited; only whole directories are exchanged. The namespace/lock and
// journal remain outside it, and user configuration is not part of the swap.
type BundleUpdate struct {
	namespace string
	journal   bundleJournal
	lock      *os.File
}

func (u *BundleUpdate) Executable() string {
	if u == nil {
		return ""
	}
	return filepath.Join(u.journal.Target, filepath.FromSlash(bundleExecutable))
}
func (u *BundleUpdate) HealthPath() string {
	if u == nil {
		return ""
	}
	return u.journal.Health
}
func (u *BundleUpdate) Close() error {
	if u == nil || u.lock == nil {
		return nil
	}
	err := unix.Flock(int(u.lock.Fd()), unix.LOCK_UN)
	err = errors.Join(err, u.lock.Close())
	u.lock = nil
	return err
}

func (u *BundleUpdate) checkOpen() error {
	if u == nil || u.lock == nil {
		return errors.New("application bundle update transaction is closed")
	}
	if err := bundleOwnedPath(u.namespace, true, true); err != nil {
		return err
	}
	if err := validateBundleJournal(u.namespace, u.journal); err != nil {
		return err
	}
	stored, err := readBundleJournal(u.namespace)
	if err != nil {
		return err
	}
	if stored.Target != u.journal.Target || stored.Stage != u.journal.Stage || stored.Health != u.journal.Health || stored.Old != u.journal.Old || stored.New != u.journal.New || stored.Platform != u.journal.Platform {
		return errors.New("application bundle update journal changed ownership")
	}
	return nil
}

func (u *BundleUpdate) VerifyCurrent() error {
	if err := u.checkOpen(); err != nil {
		return err
	}
	return verifyBundleIdentity(context.Background(), u.journal.Target, u.journal.Platform, u.journal.Old)
}

func (u *BundleUpdate) VerifyActivated() error {
	if err := u.checkOpen(); err != nil {
		return err
	}
	return verifyBundleIdentity(context.Background(), u.journal.Target, u.journal.Platform, u.journal.New)
}

func (u *BundleUpdate) state() (string, error) {
	if err := u.checkOpen(); err != nil {
		return "", err
	}
	ctx := context.Background()
	if verifyBundleIdentity(ctx, u.journal.Target, u.journal.Platform, u.journal.Old) == nil && verifyBundleIdentity(ctx, u.journal.Stage, u.journal.Platform, u.journal.New) == nil {
		return "old", nil
	}
	if verifyBundleIdentity(ctx, u.journal.Target, u.journal.Platform, u.journal.New) == nil && verifyBundleIdentity(ctx, u.journal.Stage, u.journal.Platform, u.journal.Old) == nil {
		return "new", nil
	}
	return "", fmt.Errorf("%w: live and staged bundle identities do not match the recorded transaction", ErrBundleRecoveryRequired)
}

func (u *BundleUpdate) Activate() error {
	state, err := u.state()
	if err != nil {
		return err
	}
	if state == "new" {
		return nil
	} // crash/retry after exchange; never exchange twice
	u.journal.Phase = "activating"
	if err := writeBundleJournal(u.namespace, u.journal); err != nil {
		return err
	}
	if err := exchangeBundleDirectories(u.journal.Target, u.journal.Stage); err != nil {
		return err
	}
	u.journal.Phase = "activated"
	err = errors.Join(syncDirectory(filepath.Dir(u.journal.Target)), syncDirectory(filepath.Dir(u.journal.Stage)), writeBundleJournal(u.namespace, u.journal))
	if err != nil {
		return &CommittedError{Operation: "activate application bundle", Err: err}
	}
	return nil
}

func (u *BundleUpdate) Rollback() error {
	state, err := u.state()
	if err != nil {
		return err
	}
	if state == "old" {
		return nil
	}
	u.journal.Phase = "rolling-back"
	if err := writeBundleJournal(u.namespace, u.journal); err != nil {
		return err
	}
	if err := exchangeBundleDirectories(u.journal.Target, u.journal.Stage); err != nil {
		return err
	}
	u.journal.Phase = "rolled-back"
	err = errors.Join(syncDirectory(filepath.Dir(u.journal.Target)), syncDirectory(filepath.Dir(u.journal.Stage)), writeBundleJournal(u.namespace, u.journal))
	if err != nil {
		return &CommittedError{Operation: "restore application bundle", Err: err}
	}
	return nil
}

func (u *BundleUpdate) DiscardStaged() error {
	state, err := u.state()
	if err != nil {
		return err
	}
	if state != "old" {
		return errors.New("cannot discard the rollback bundle of an activated update")
	}
	u.journal.Phase = "discarding"
	if err := writeBundleJournal(u.namespace, u.journal); err != nil {
		return err
	}
	if err := removeBundleStage(u.namespace, u.journal.Stage); err != nil {
		return err
	}
	return removeBundleProof(u.namespace, u.journal)
}

// RENAME_SWAP preserves a continuously present target and an intact rollback.
// There is deliberately no two-rename fallback for unsupported filesystems.
func exchangeBundleDirectories(target, stage string) error {
	parent, err := unix.Open(filepath.Dir(target), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	staging, err := unix.Open(filepath.Dir(stage), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(staging)
	if err := unix.RenameatxNp(parent, filepath.Base(target), staging, filepath.Base(stage), unix.RENAME_SWAP); err != nil {
		return fmt.Errorf("atomic application bundle exchange (no administrator or non-atomic fallback): %w", err)
	}
	return nil
}

func bundleMountPresent(mount, stageDir string) bool {
	var mounted, parent unix.Stat_t
	return unix.Stat(mount, &mounted) == nil && unix.Stat(stageDir, &parent) == nil && mounted.Dev != parent.Dev
}

// A fresh update may clean a transaction only when its actual identities
// prove no unaccepted new application remains installed. A committed but
// unaccepted update is preserved for recovery, not guessed successful.
func reconcileCompletedBundle(ctx context.Context, namespace string, j bundleJournal) error {
	if j.Phase == "accepted" {
		if err := verifyBundleIdentity(ctx, j.Target, j.Platform, j.New); err != nil {
			return fmt.Errorf("%w: accepted target changed", ErrBundleRecoveryRequired)
		}
	} else if j.Phase == "discarding" {
		if err := verifyBundleIdentity(ctx, j.Target, j.Platform, j.Old); err != nil {
			return fmt.Errorf("%w: discarded transaction target changed", ErrBundleRecoveryRequired)
		}
	} else {
		if verifyBundleIdentity(ctx, j.Target, j.Platform, j.Old) != nil || verifyBundleIdentity(ctx, j.Stage, j.Platform, j.New) != nil {
			return fmt.Errorf("%w: rollback bundle retained", ErrBundleRecoveryRequired)
		}
		// Establish durable cleanup authority before removing the first member.
		// A crash during removal can then resume without requiring an already
		// partially removed candidate to retain its complete former fingerprint.
		j.Phase = "discarding"
		if err := writeBundleJournal(namespace, j); err != nil {
			return err
		}
	}
	if err := removeBundleStage(namespace, j.Stage); err != nil {
		return err
	}
	return removeBundleProof(namespace, j)
}

func ValidateBundleHealthPath(executable, health string) error {
	target, namespace, err := bundlePaths(executable)
	if err != nil {
		return err
	}
	j, err := readBundleJournal(namespace)
	if err != nil {
		return err
	}
	if j.Target != target || j.Health != health || filepath.Clean(health) != health {
		return errors.New("health marker does not belong to this application bundle update")
	}
	if err := verifyBundleIdentity(context.Background(), target, j.Platform, j.New); err != nil {
		return fmt.Errorf("verify application update health target: %w", err)
	}
	return nil
}

func readBundleHealth(path string, limit int64) ([]byte, error) {
	if err := bundleOwnedPath(path, false, true); err != nil {
		return nil, err
	}
	i, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if i.Size() > limit {
		return nil, errors.New("application update health proof exceeds its bound")
	}
	return os.ReadFile(path)
}

// This is called only by the exact replacement child. It accepts neither a
// normal launch nor another version/PID as authority to delete the old bundle.
func CompleteAcceptedBundleUpdate(executable, health string, onAccepted func() error) error {
	if health == "" {
		return nil
	}
	if err := ValidateBundleHealthPath(executable, health); err != nil {
		return err
	}
	target, namespace, err := bundlePaths(executable)
	if err != nil {
		return err
	}
	j, err := readBundleJournal(namespace)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		accepted, e := readBundleHealth(HealthAcceptedPath(health), 32)
		if e == nil && strings.TrimSpace(string(accepted)) == "accepted" {
			break
		}
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if time.Now().After(deadline) {
			return errors.New("application update watchdog did not acknowledge health")
		}
		time.Sleep(250 * time.Millisecond)
	}
	ready, err := readBundleHealth(health, 32)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(ready)) != "ok" {
		return errors.New("application update ready proof is invalid")
	}
	data, err := readBundleHealth(HealthInfoPath(health), 4096)
	if err != nil {
		return err
	}
	var info HealthInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return err
	}
	if info.PID != os.Getpid() || info.Version != j.New.Version {
		return errors.New("application update acknowledgement belongs to another process or version")
	}
	if onAccepted != nil {
		if err := onAccepted(); err != nil {
			return err
		}
	}
	deadline = time.Now().Add(90 * time.Second)
	var lock *os.File
	for {
		lock, err = lockBundleNamespace(namespace)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrUpdateInProgress) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
	defer func() { _ = unix.Flock(int(lock.Fd()), unix.LOCK_UN); _ = lock.Close() }()
	latest, err := readBundleJournal(namespace)
	if err != nil {
		return err
	}
	if latest.Target != target || latest.Health != health || latest.Old != j.Old || latest.New != j.New || latest.Stage != j.Stage {
		return errors.New("application update transaction changed before acknowledgement")
	}
	if err := verifyBundleIdentity(context.Background(), target, j.Platform, j.New); err != nil {
		return err
	}
	if latest.Phase != "accepted" {
		if err := verifyBundleIdentity(context.Background(), j.Stage, j.Platform, j.Old); err != nil {
			return err
		}
		latest.Phase = "accepted"
		if err := writeBundleJournal(namespace, latest); err != nil {
			return err
		}
	}
	if err := removeBundleStage(namespace, j.Stage); err != nil {
		return err
	}
	return removeBundleProof(namespace, j)
}
