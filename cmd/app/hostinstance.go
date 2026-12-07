// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	hostInstanceLockName       = ".multidex-host.instance.lock"
	hostRestartGateName        = ".multidex-host.restart.lock"
	hostRestartGateBypassEnv   = "QUARDEXUS_HOST_RESTART_GATE_BYPASS"
	hostRestartGateBypassValue = "verified-update-child"
)

var (
	errHostFileLocked        = errors.New("host lock is held")
	errHostAlreadyRunning    = errors.New("this Multidex installation is already running")
	errHostRestartInProgress = errors.New("this Multidex installation is restarting")
)

func hostModeOwnsInstallation(mode hostMode) bool {
	// --daemon is only a short-lived launcher. Its --daemon-child owns the
	// installation after the launcher returns.
	return mode != hostDaemon
}

func hostModeName(mode hostMode) string {
	switch mode {
	case hostGUI:
		return "gui"
	case hostConsole:
		return "console"
	case hostServer:
		return "server"
	case hostDaemon:
		return "daemon-launcher"
	case hostDaemonChild:
		return "daemon-child"
	default:
		return fmt.Sprintf("unknown-%d", mode)
	}
}

func hostLockPath(installationRoot, name string) (string, error) {
	if name != hostInstanceLockName && name != hostRestartGateName {
		return "", fmt.Errorf("unknown host lock name %q", name)
	}
	root, err := resolvedHostInstallationRoot(installationRoot)
	if err != nil {
		return "", err
	}
	layout, err := resolvePortableRuntimeLayout(root)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(layout.Locks, 0o700); err != nil {
		return "", fmt.Errorf("create host lock directory: %w", err)
	}
	info, err := os.Lstat(layout.Locks)
	if err != nil {
		return "", fmt.Errorf("inspect host lock directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("host lock directory is not a plain directory")
	}
	return filepath.Join(layout.Locks, name), nil
}

// legacyHostLockPath identifies the target-adjacent lock namespace used by
// v0.6.65. It is deliberately pure: new versions may open an existing file at
// this path, but must never create one there. An exact legacy file retained by
// the current process is removed after its lock is released; from that first
// successful current lifecycle onward the clean portable layout takes
// precedence over downgrade concurrency compatibility.
func legacyHostLockPath(installationRoot, name string) (string, error) {
	if name != hostInstanceLockName && name != hostRestartGateName {
		return "", fmt.Errorf("unknown host lock name %q", name)
	}
	root, err := resolvedHostInstallationRoot(installationRoot)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, name), nil
}

func resolvedHostInstallationRoot(installationRoot string) (string, error) {
	root, err := filepath.Abs(installationRoot)
	if err != nil {
		return "", fmt.Errorf("resolve installation root: %w", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil {
		root = resolved
	}
	return filepath.Clean(root), nil
}

// tryAcquireHostFileLockSet first takes the current portable lock, then also
// takes the v0.6.65 target-adjacent lock when that file already exists. The
// legacy open is non-creating and the returned lock retains both OS locks for
// its full lifetime. Close removes only the exact captured legacy file after
// releasing it; a missing, substituted or non-regular path is left untouched.
func tryAcquireHostFileLockSet(installationRoot, name string) (*hostFileLock, error) {
	path, err := hostLockPath(installationRoot, name)
	if err != nil {
		return nil, err
	}
	lock, err := tryAcquireHostFileLock(path)
	if err != nil {
		return nil, err
	}
	legacyPath, err := legacyHostLockPath(installationRoot, name)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	legacy, exists, err := tryAcquireExistingHostFileLock(legacyPath)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	if exists {
		lock.legacy = legacy
	}
	return lock, nil
}

// captureLegacyHostLockCleanup records the identity reached through an
// already-open, already-locked legacy handle. Only OPEN_EXISTING callers use
// it: portable locks must remain reusable inside multistor/runtime/locks.
func captureLegacyHostLockCleanup(lock *hostFileLock, path string) error {
	if lock == nil || lock.file == nil {
		return errors.New("legacy host lock handle is unavailable")
	}
	opened, err := lock.file.Stat()
	if err != nil {
		return fmt.Errorf("inspect opened legacy host lock: %w", err)
	}
	named, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect named legacy host lock: %w", err)
	}
	if !opened.Mode().IsRegular() || !named.Mode().IsRegular() || named.Mode()&os.ModeSymlink != 0 {
		return errors.New("legacy host lock is not a plain file")
	}
	if !sameCapturedHostLockFile(opened, named) {
		return errors.New("legacy host lock changed while opening")
	}
	retained, err := retainPlatformHostLockIdentity(path, opened)
	if err != nil {
		return fmt.Errorf("retain legacy host lock identity: %w", err)
	}
	lock.cleanupPath = path
	lock.cleanupIdentity = opened
	lock.cleanupHandle = retained
	return nil
}

// cleanupCapturedLegacyHostLock removes a released legacy pathname only while
// it still names the same regular file captured through the locked handle.
// Path disappearance or substitution means ownership has ended and is a safe
// no-op; in particular this never follows or removes a replacement symlink.
func cleanupCapturedLegacyHostLock(path string, captured os.FileInfo, retained *os.File) (result error) {
	if retained != nil {
		defer func() { result = errors.Join(result, retained.Close()) }()
	}
	if path == "" || captured == nil || retained == nil {
		return nil
	}
	named, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect released legacy host lock: %w", err)
	}
	if !sameCapturedHostLockFile(captured, named) {
		return nil
	}
	if err := removePlatformCapturedHostLock(path, captured, retained); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove released legacy host lock: %w", err)
	}
	return nil
}

func sameCapturedHostLockFile(captured, named os.FileInfo) bool {
	return captured != nil &&
		named != nil &&
		captured.Mode().IsRegular() &&
		named.Mode().IsRegular() &&
		named.Mode()&os.ModeSymlink == 0 &&
		os.SameFile(captured, named) &&
		captured.Size() == named.Size() &&
		captured.ModTime().Equal(named.ModTime()) &&
		samePlatformHostLockIdentity(captured, named)
}

// acquireHostInstance admits one normal host for an installation. A normal
// launch briefly owns the restart gate while it takes the lifetime lock. An
// updater child bypasses only that gate; it still must own the same lifetime
// lock before it can read configuration or bind a listener.
func acquireHostInstance(installationRoot string, restartGateBypass bool) (*hostFileLock, error) {
	if !restartGateBypass {
		gate, err := tryAcquireHostFileLockSet(installationRoot, hostRestartGateName)
		if errors.Is(err, errHostFileLocked) {
			return nil, errHostRestartInProgress
		}
		if err != nil {
			return nil, fmt.Errorf("acquire host restart gate: %w", err)
		}
		defer gate.Close()
	}

	instance, err := tryAcquireHostFileLockSet(installationRoot, hostInstanceLockName)
	if errors.Is(err, errHostFileLocked) {
		return nil, errHostAlreadyRunning
	}
	if err != nil {
		return nil, fmt.Errorf("acquire host instance lock: %w", err)
	}
	return instance, nil
}

// acquireHostRestartGate closes the updater hand-off gap. The old host or the
// detached Windows helper owns this gate before the old lifetime lock is
// released and keeps it until the replacement owns that lifetime lock.
func acquireHostRestartGate(installationRoot string, wait time.Duration) (*hostFileLock, error) {
	deadline := time.Now().Add(wait)
	for {
		gate, lockErr := tryAcquireHostFileLockSet(installationRoot, hostRestartGateName)
		if lockErr == nil {
			return gate, nil
		}
		if !errors.Is(lockErr, errHostFileLocked) || wait <= 0 || !time.Now().Before(deadline) {
			if errors.Is(lockErr, errHostFileLocked) {
				return nil, errHostRestartInProgress
			}
			return nil, fmt.Errorf("acquire host restart gate: %w", lockErr)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// consumeHostRestartGateBypass is one-shot and is called only after helper and
// built-in-engine roles have returned. Unsetting it prevents descendants from
// inheriting updater authority.
func consumeHostRestartGateBypass() bool {
	value := os.Getenv(hostRestartGateBypassEnv)
	_ = os.Unsetenv(hostRestartGateBypassEnv)
	return value == hostRestartGateBypassValue
}

func withHostRestartGateBypass(env []string) []string {
	prefix := strings.ToUpper(hostRestartGateBypassEnv) + "="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if strings.HasPrefix(strings.ToUpper(item), prefix) {
			continue
		}
		out = append(out, item)
	}
	return append(out, hostRestartGateBypassEnv+"="+hostRestartGateBypassValue)
}

func withoutHostRestartGateBypass(env []string) []string {
	prefix := strings.ToUpper(hostRestartGateBypassEnv) + "="
	out := make([]string, 0, len(env))
	for _, item := range env {
		if !strings.HasPrefix(strings.ToUpper(item), prefix) {
			out = append(out, item)
		}
	}
	return out
}

func logHostStartup(outcome string, mode hostMode, installationRoot, executable string, args []string, updateChild bool) {
	digest := sha256.New()
	shape := make([]string, 0, len(args))
	for _, argument := range args {
		redacted := startupArgumentShape(argument)
		_, _ = digest.Write([]byte(redacted))
		_, _ = digest.Write([]byte{0})
		shape = append(shape, redacted)
	}
	sum := digest.Sum(nil)
	log.Printf(
		"Host startup: outcome=%s pid=%d ppid=%d role=%s root=%q executable=%q argc=%d argv_shape=%q argv_sha256=%x update_child=%t",
		outcome,
		os.Getpid(),
		os.Getppid(),
		hostModeName(mode),
		installationRoot,
		executable,
		len(args),
		shape,
		sum[:8],
		updateChild,
	)
}

func startupArgumentShape(argument string) string {
	switch argument {
	case "--console", "--tui", "--server", "--daemon", "-d", "--daemon-child":
		return argument
	}
	if strings.HasPrefix(argument, "--") {
		if equal := strings.IndexByte(argument, '='); equal >= 0 {
			return argument[:equal] + "=<redacted>"
		}
		return argument
	}
	if strings.HasPrefix(argument, "-") {
		return "<option>"
	}
	return "<value>"
}
