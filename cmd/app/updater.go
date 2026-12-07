// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/selfupdate"
)

// downloadProgressThrottle limits self-update download progress to about
// seven events a second; the bus drops nothing important at this rate. The
// final byte count always passes, and so does a restart from zero: a broken
// transfer is repeated from the start, and the bar must drop back with it.
type downloadProgressThrottle struct{ last time.Time }

func (t *downloadProgressThrottle) allow(done, total int64) bool {
	if done != 0 && done != total && time.Since(t.last) < 150*time.Millisecond {
		return false
	}
	t.last = time.Now()
	return true
}

// pendingUpdate is a verified, fully downloaded release waiting for the
// webview to close. Windows delegates it to a detached helper; POSIX applies
// it from the old process after Run returns.
type pendingUpdate struct {
	staged          string
	target          string
	version         string
	size            int64
	sha256          string
	args            []string
	workDir         string
	httpPort        int // actual API port, pinned after rebind exclusion and before shutdown
	lock            *selfupdate.UpdateLock
	bundle          *selfupdate.BundleUpdate
	deb             bool          // installed by the system package manager; only relaunch
	shutdownTimeout time.Duration // runtime cleanup budget passed to an external updater
}

var (
	// Capture the caller's directory before main normalizes the process CWD to
	// the installation directory. A restarted application must observe the
	// same argv/CWD contract as the instance it replaces.
	initialWorkingDirectory = func() string {
		cwd, err := os.Getwd()
		if err != nil {
			return ""
		}
		return cwd
	}()

	pendingMu sync.Mutex
	pending   *pendingUpdate
	// Keep the lock handle reachable until the old Windows process exits. The
	// helper waits for that exact PID before acquiring the same SMB lock.
	delegatedPending *pendingUpdate

	updateDownloadMu        sync.Mutex
	updateDownloadCancel    context.CancelFunc
	updateDownloadRunID     uint64
	updateDownloadDone      chan struct{}
	updateDownloadCancelled bool
	updateApplyClaimed      bool
	updateShuttingDown      bool
)

// preparePendingUpdateHandoff delegates a claimed update on platforms that
// need an external replacer (Windows). It is intentionally called before the
// server shutdown path, which can be delayed by a stuck module. Platforms with
// atomic running-image replacement leave pending untouched for the existing
// in-process apply path.
func preparePendingUpdateHandoff(shutdownTimeout time.Duration) bool {
	p := takePendingUpdate()
	if p == nil {
		return false
	}
	p.shutdownTimeout = shutdownTimeout
	handled, err := handoffPendingUpdate(p)
	if !handled || err != nil {
		if err != nil {
			log.Printf("Update helper hand-off failed: %v", err)
		}
		pendingMu.Lock()
		pending = p
		pendingMu.Unlock()
		return false
	}
	delegatedPending = p
	return true
}

func takePendingUpdate() *pendingUpdate {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	p := pending
	pending = nil
	return p
}

func hasPendingUpdate() bool {
	pendingMu.Lock()
	defer pendingMu.Unlock()
	return pending != nil
}

func beginUpdateDownload() (context.Context, uint64, bool) {
	updateDownloadMu.Lock()
	defer updateDownloadMu.Unlock()
	if updateDownloadCancel != nil || updateShuttingDown {
		return nil, 0, false
	}
	// The transport bounds connection/header waits and body stalls. Keep this
	// owner cancellable for Later/shutdown, but let a progressing slow download
	// finish regardless of its total duration.
	ctx, cancel := context.WithCancel(context.Background())
	updateDownloadRunID++
	updateDownloadCancel = cancel
	updateDownloadCancelled = false
	updateDownloadDone = make(chan struct{})
	return ctx, updateDownloadRunID, true
}

func finishUpdateDownload(runID uint64) {
	updateDownloadMu.Lock()
	if updateDownloadRunID != runID || updateDownloadCancel == nil {
		updateDownloadMu.Unlock()
		return
	}
	cancel := updateDownloadCancel
	done := updateDownloadDone
	updateDownloadCancel = nil
	updateDownloadDone = nil
	updateDownloadMu.Unlock()
	cancel()
	close(done)
}

func cancelActiveUpdateDownload() bool {
	updateDownloadMu.Lock()
	if updateApplyClaimed {
		updateDownloadMu.Unlock()
		return false
	}
	cancel := updateDownloadCancel
	if cancel != nil {
		// Claiming restart and accepting cancellation use the same mutex. Once
		// Later succeeds, even an already-prepared downloader cannot claim apply.
		updateDownloadCancelled = true
	}
	updateDownloadMu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

// beginUpdateShutdown atomically closes the hand-off gate before cancelling a
// downloader. Either the downloader has already claimed pending ownership (in
// which case the verified update applies), or shutdown wins and no later
// goroutine can turn a normal window close into an update.
func beginUpdateShutdown() {
	updateDownloadMu.Lock()
	updateShuttingDown = true
	cancel := updateDownloadCancel
	updateDownloadMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func claimPendingUpdate(runID uint64, p *pendingUpdate) bool {
	updateDownloadMu.Lock()
	defer updateDownloadMu.Unlock()
	if updateShuttingDown || updateApplyClaimed || updateDownloadCancelled || updateDownloadRunID != runID ||
		updateDownloadCancel == nil {
		return false
	}
	pendingMu.Lock()
	pending = p
	pendingMu.Unlock()
	updateApplyClaimed = true
	return true
}

// waitActiveUpdateDownload joins the native downloader before the WebView is
// destroyed. Without this barrier its progress callback or Dispatch can race a
// freed webview handle, and process exit can interrupt staged-file cleanup.
func waitActiveUpdateDownload(timeout time.Duration) bool {
	updateDownloadMu.Lock()
	done := updateDownloadDone
	updateDownloadMu.Unlock()
	if done == nil {
		return true
	}
	if timeout <= 0 {
		<-done
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// runHostUpdater verifies a signed release synchronously (cheap, local) and
// then downloads it in the background for both native and browser frontends.
// Progress streams to the UI through the shared event bus as "self_update"
// events: {stage, done, total, version, error}. Once the download is staged,
// the window closes and the platform-specific replacement path takes over.
func runHostUpdater(restart func(), publish func(string, interface{}), manifestJSON, expectedProduct, localVersion string, observe func(string, string)) string {
	target, err := os.Executable()
	if err != nil {
		return err.Error()
	}
	kind, err := desktopPackageType(target, runtime.GOOS)
	if err != nil {
		return "cannot identify this installation for update: " + err.Error()
	}
	if message := packagedUpdateMessage(kind); message != "" {
		return message
	}
	if restart == nil {
		return "self-update requires a host restart path"
	}
	var manifest selfupdate.Manifest
	if err := json.Unmarshal([]byte(manifestJSON), &manifest); err != nil {
		return "invalid update metadata: " + err.Error()
	}
	platform := runtime.GOOS + "-" + runtime.GOARCH
	if err := selfupdate.Verify(manifest, expectedProduct, localVersion, platform, selfupdate.TrustedPublicKey()); err != nil {
		return "update rejected: " + err.Error()
	}
	if err := validateHostUpdateArtifact(kind, manifest, platform); err != nil {
		return "update rejected: " + err.Error()
	}

	ctx, runID, ok := beginUpdateDownload()
	if !ok {
		return "an update download is already running"
	}
	if kind == "deb" {
		go runDebUpdateDownload(ctx, runID, restart, publish, manifest, target, observe)
		return ""
	}
	if kind == "app" {
		go runBundleUpdateDownload(ctx, runID, restart, publish, manifest, selfupdate.BundleUpdateOptions{
			Executable: target, Product: expectedProduct, LocalVersion: localVersion,
			Platform: platform, PublicKey: selfupdate.TrustedPublicKey(),
		}, observe)
		return ""
	}
	// Startup artifact cleanup holds this same lock for up to ~90s, so an
	// immediate refusal here would blame a concurrent update for what is really
	// a boot-time sweep. Wait briefly before giving up, and say which it was.
	updateLock, err := acquireUpdateLockWithGrace(target, updateLockStartupGrace)
	if err != nil {
		finishUpdateDownload(runID)
		if errors.Is(err, selfupdate.ErrUpdateInProgress) {
			return "this installation is busy finishing a previous update; try again in a moment"
		}
		return "cannot lock this installation for update: " + err.Error()
	}
	go runUpdateDownload(ctx, runID, restart, publish, manifest, target, updateLock, observe)
	return ""
}

// The signature authenticates the artifact, but does not make an installer
// interchangeable with a portable executable.
func validateHostUpdateArtifact(kind string, manifest selfupdate.Manifest, platform string) error {
	if kind == "app" {
		architecture := strings.TrimPrefix(platform, "darwin-")
		if manifest.Product != "multidex" || (architecture != "arm64" && architecture != "amd64") ||
			manifest.Filename != "multidex-app_"+manifest.Version+"_darwin_"+architecture+".dmg" {
			return errors.New("this macOS application requires its signed DMG update")
		}
		return nil
	}
	if kind == "deb" {
		if manifest.Product != "multidex" || !strings.HasPrefix(platform, "linux-") ||
			manifest.Filename != debUpdateFilename(manifest.Version, platform) {
			return errors.New("this Debian installation requires its signed package update")
		}
		return nil
	}
	name := strings.ToLower(manifest.Filename)
	if strings.HasSuffix(name, ".dmg") || strings.HasSuffix(name, ".deb") {
		return errors.New("a desktop installer cannot replace a portable executable")
	}
	return nil
}

// nativeCancelUpdater accepts cancellation only while the downloader still
// owns the hand-off. Once a verified update has claimed restart ownership the
// UI gets an explicit too-late result instead of a false cancellation.
func nativeCancelUpdater() string {
	if !cancelActiveUpdateDownload() {
		return "the verified update is already preparing to restart"
	}
	return ""
}

// runUpdateDownload is the background half of runHostUpdater.
// updateLockStartupGrace bounds the wait for the per-installation update lock.
// Startup artifact cleanup can hold it for most of a minute; a real concurrent
// update holds it far longer, so this separates the two without hanging the UI.
const updateLockStartupGrace = 20 * time.Second

// acquireUpdateLockWithGrace retries only the "already in progress" case: any
// other failure is a real problem and is reported immediately.
func acquireUpdateLockWithGrace(target string, grace time.Duration) (*selfupdate.UpdateLock, error) {
	deadline := time.Now().Add(grace)
	for {
		lock, err := selfupdate.AcquireUpdateLock(target)
		if err == nil || !errors.Is(err, selfupdate.ErrUpdateInProgress) || !time.Now().Before(deadline) {
			return lock, err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func runUpdateDownload(ctx context.Context, runID uint64, restart func(), publish func(string, interface{}), manifest selfupdate.Manifest, target string, updateLock *selfupdate.UpdateLock, observe func(string, string)) {
	lockTransferred := false
	terminalStage, terminalError := "", ""
	defer func() {
		finishUpdateDownload(runID)
		if !lockTransferred {
			if err := updateLock.Close(); err != nil {
				log.Printf("Unable to release update lock: %v", err)
			}
		}
		// Only now can an orchestrator treat failure/cancellation as proof
		// that no downloader or deferred apply remains behind this operation.
		if observe != nil && terminalStage != "" {
			observe(terminalStage, terminalError)
		}
	}()
	emit := func(stage string, extra map[string]interface{}) {
		if stage == "error" || stage == "cancelled" {
			terminalStage = stage
			if stage == "error" {
				terminalStage = "failed"
			}
			if extra != nil {
				terminalError, _ = extra["error"].(string)
			}
		} else if observe != nil {
			observe(stage, "")
		}
		payload := map[string]interface{}{"stage": stage, "version": manifest.Version}
		for k, v := range extra {
			payload[k] = v
		}
		if publish != nil {
			publish("self_update", payload)
		}
	}
	fail := func(err error) {
		log.Printf("Self-update failed: %v", err)
		emit("error", map[string]interface{}{"error": err.Error()})
	}

	emit("downloading", map[string]interface{}{"done": int64(0), "total": manifest.Size})
	var progress downloadProgressThrottle
	staged, err := selfupdate.DownloadVerifiedWithProgress(ctx, manifest, target, func(done, total int64) {
		if progress.allow(done, total) {
			emit("downloading", map[string]interface{}{"done": done, "total": total})
		}
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			log.Printf("Self-update download cancelled")
			emit("cancelled", nil)
			return
		}
		fail(err)
		return
	}
	if ctx.Err() != nil {
		if removeErr := selfupdate.RemoveStagedDownload(staged); removeErr != nil {
			log.Printf("Unable to remove cancelled staged update: %v", removeErr)
		}
		log.Printf("Self-update download cancelled after staging")
		emit("cancelled", nil)
		return
	}

	log.Printf("Update v%s staged; waiting briefly before apply", manifest.Version)
	emit("launching", nil)
	// Give the UI a beat to render the restart notice. Later can still cancel
	// during this grace period without leaving a staged executable behind.
	timer := time.NewTimer(800 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		if removeErr := selfupdate.RemoveStagedDownload(staged); removeErr != nil {
			log.Printf("Unable to remove cancelled staged update: %v", removeErr)
		}
		log.Printf("Self-update cancelled before apply")
		emit("cancelled", nil)
		return
	case <-timer.C:
	}
	if !claimPendingUpdate(runID, &pendingUpdate{
		staged: staged, target: target, version: manifest.Version,
		size: manifest.Size, sha256: manifest.SHA256,
		args: currentHostRestartArgs(), workDir: initialWorkingDirectory,
		lock: updateLock,
	}) {
		if removeErr := selfupdate.RemoveStagedDownload(staged); removeErr != nil {
			log.Printf("Unable to remove staged update after shutdown won the hand-off: %v", removeErr)
		}
		log.Printf("Self-update cancelled before pending hand-off")
		emit("cancelled", nil)
		return
	}
	lockTransferred = true
	log.Printf("Update v%s staged; stopping the host to apply", manifest.Version)
	// The host owns its lifecycle: desktop dispatches to the WebView thread,
	// server/console leave their run loop. Both join this downloader before apply.
	restart()
}

// finishHostShutdown is shared by desktop, server and console hosts, so a
// browser-triggered update keeps the same lock, helper and rollback guarantees.
func finishHostShutdown(shutdown func(), shutdownTimeout time.Duration, installationDirectory string, releaseHostInstance func(), stopHTTP ...func() (int, error)) int {
	if shutdownTimeout <= 0 {
		shutdownTimeout = 15 * time.Second
	}
	beginUpdateShutdown()
	var portErr error
	if len(stopHTTP) > 0 && stopHTTP[0] != nil {
		var actualPort int
		actualPort, portErr = stopHTTP[0]()
		if portErr == nil {
			portErr = pinPendingUpdateHTTPPort(actualPort)
		}
		if portErr != nil {
			log.Printf("Update restart port could not be preserved; activation postponed: %v", portErr)
		}
	}
	if !waitActiveUpdateDownload(15 * time.Second) {
		log.Printf("Waiting for update download cleanup before host shutdown")
		waitActiveUpdateDownload(0)
	}
	updateDelegated := false
	if portErr == nil {
		updateDelegated = preparePendingUpdateHandoff(shutdownTimeout)
	}
	if updateDelegated {
		log.Printf("Update phase: replacement delegated before server shutdown")
	}
	inference.CloseBuiltinHost()
	if !shutdownRuntime(shutdown, true, shutdownTimeout) {
		log.Printf("Runtime shutdown exceeded %s; unfinished module cleanup will need reconciliation on the next start", shutdownTimeout)
	}
	if portErr != nil {
		// Retain the verified staged package; never activate with an unknown
		// origin or guess a port from persisted configuration.
		return 1
	}
	var directRestartGate *hostFileLock
	if !updateDelegated && hasPendingUpdate() {
		var err error
		directRestartGate, err = acquireHostRestartGate(installationDirectory, 15*time.Second)
		if err != nil {
			log.Printf("Update phase: restart gate unavailable; verified update postponed: %v", err)
			return 1
		}
		releaseHostInstance()
	}
	if !updateDelegated {
		applyPendingUpdate()
	}
	if directRestartGate != nil {
		if err := directRestartGate.Close(); err != nil {
			log.Printf("Update phase: restart gate release failed: %v", err)
		}
	}
	runtime.KeepAlive(delegatedPending)
	return 0
}

// shutdownRuntime optionally bounds graceful runtime teardown. Desktop exits
// always use a bound: after the window and owned engine are closed, a stuck
// module must not leave an invisible Multidex process alive indefinitely. The
// updater uses the same boundary before proceeding with replacement.
func shutdownRuntime(shutdown func(), bounded bool, timeout time.Duration) bool {
	if !bounded || timeout <= 0 {
		shutdown()
		return true
	}
	done := make(chan struct{})
	go func() {
		shutdown()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// resolveUpdateRestartDirectory keeps the caller's original CWD whenever it
// still exists. If that directory vanished while the update was downloading,
// restarting beside the executable is safer than completing the swap and then
// failing both the new launch and the rollback relaunch with an invalid Dir.
func resolveUpdateRestartDirectory(preferred, target string) string {
	fallback := filepath.Dir(target)
	if preferred == "" {
		return fallback
	}
	resolved, err := filepath.Abs(preferred)
	if err != nil {
		return fallback
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return fallback
	}
	return resolved
}

// applyPendingUpdate is the direct POSIX path (and a last-resort Windows
// fallback if helper hand-off could not start). The old process swaps the
// executable, starts the new version and stays alive as its watchdog: if the
// new process never reports healthy, the old file is restored and relaunched.
func applyPendingUpdate() {
	p := takePendingUpdate()
	if p == nil {
		return
	}
	if p.bundle != nil {
		applyPendingBundleUpdate(p)
		return
	}
	if p.deb {
		applyPendingDebUpdate(p)
		return
	}
	defer func() {
		if p.lock != nil {
			if err := p.lock.Close(); err != nil {
				log.Printf("Unable to release update lock: %v", err)
			}
		}
	}()
	cleanupStaged := true
	defer func() {
		if cleanupStaged {
			if err := selfupdate.RemoveStagedDownload(p.staged); err != nil {
				log.Printf("Unable to remove staged update: %v", err)
			}
		}
	}()

	log.Printf("Applying update v%s", p.version)
	restartDir := resolveUpdateRestartDirectory(p.workDir, p.target)
	oldSize, oldSHA256, err := selfupdate.FingerprintExecutable(p.target)
	if err != nil {
		log.Printf("Current executable could not be fingerprinted for safe rollback: %v", err)
		return
	}
	if err := selfupdate.VerifyStagedFile(p.staged, p.size, p.sha256); err != nil {
		log.Printf("Staged update failed its pre-activation check: %v", err)
		if relaunchErr := relaunchVerifiedExecutable(p.target, oldSize, oldSHA256, p.args, restartDir, p.httpPort); relaunchErr != nil {
			log.Printf("Relaunch of the current version failed: %v", relaunchErr)
		}
		return
	}
	// Free the fixed engine port before the new version boots: this (old)
	// process lingers as the update watchdog, and keeping the listener alive
	// would push the new instance onto a random ephemeral port — a different
	// browser origin, so the engine's cached model shards would look empty
	// for that entire run (observed as "not cached" + a full re-download
	// right after every self-update).
	log.Printf("Update phase: closing the built-in engine host")
	inference.CloseBuiltinHost()
	log.Printf("Update phase: current runtime stopped; swapping executable")

	backup, err := selfupdate.BackupPath(p.target)
	if err != nil {
		log.Printf("Update rollback path failed: %v", err)
		if startErr := relaunchVerifiedExecutable(p.target, oldSize, oldSHA256, p.args, restartDir, p.httpPort); startErr != nil {
			log.Printf("Relaunch after rollback-path failure also failed: %v", startErr)
		}
		return
	}
	if err := selfupdate.Swap(p.staged, p.target, backup); err != nil && !selfupdate.IsCommittedError(err) {
		// A share or antivirus can refuse to rename a running image. The window
		// is already gone at this point, so silently exiting would strand the
		// user with nothing: relaunch the version that is still on disk.
		log.Printf("Update swap failed: %v", err)
		if rlErr := relaunchVerifiedExecutable(p.target, oldSize, oldSHA256, p.args, restartDir, p.httpPort); rlErr != nil {
			log.Printf("Relaunch of the current version failed: %v", rlErr)
		}
		return
	} else if err != nil {
		log.Printf("Update activation durability warning: %v", err)
	}
	log.Printf("Update phase: executable swapped; starting v%s", p.version)
	cleanupStaged = false

	healthPath, err := reserveHealthPath(p.target)
	if err != nil {
		log.Printf("Update health marker failed: %v", err)
		if rbErr := rollbackAndRelaunch(p.target, backup, oldSize, oldSHA256, p.args, restartDir, p.httpPort); rbErr != nil {
			log.Printf("Rollback failed: %v", rbErr)
		}
		return
	}
	healthAccepted := false
	defer func() {
		if !healthAccepted {
			removeHealthFiles(healthPath)
		}
	}()
	if err := selfupdate.VerifyExecutable(p.target, p.size, p.sha256); err != nil {
		log.Printf("Activated update failed its pre-launch check: %v", err)
		if rbErr := rollbackAndRelaunch(p.target, backup, oldSize, oldSHA256, p.args, restartDir, p.httpPort); rbErr != nil {
			log.Printf("Rollback failed: %v", rbErr)
		}
		return
	}

	cmd := exec.Command(p.target, p.args...)
	cmd.Dir = restartDir
	cmd.SysProcAttr = updaterRelaunchSysProcAttr()
	cmd.Env = withHostRestartGateBypass(withUpdateHTTPPortEnv(append(os.Environ(), selfupdate.HealthEnv+"="+healthPath), p.httpPort))
	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		log.Printf("Start of the new version failed: %v", err)
		if rbErr := rollbackAndRelaunch(p.target, backup, oldSize, oldSHA256, p.args, restartDir, p.httpPort); rbErr != nil {
			log.Printf("Rollback failed: %v", rbErr)
		}
		return
	}
	tracked := trackUpdateProcessTree(cmd, p.target, startedAt)
	if !tracked {
		log.Printf("Replacement process identity could not be pinned; rollback will remain disabled unless the release becomes healthy")
	}
	defer releaseUpdateProcessTree(cmd)
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
		close(exitCh)
	}()

	// Child startup itself permits 60s for the server plus 30s for a single-app
	// module. Give those bounded phases real margin, then require the exact
	// version/PID to stay alive briefly before relinquishing rollback.
	if err := selfupdate.WaitVerifiedHealth(
		healthPath, exitCh, 120*time.Second, 2*time.Second, p.version, cmd.Process.Pid,
	); err != nil {
		log.Printf("New version unhealthy: %v", err)
		if terminateErr := terminateUpdateProcess(cmd, exitCh, 15*time.Second); terminateErr != nil {
			// The backup is intentionally retained. Replacing target while an
			// unconfirmed process may still execute it is less recoverable than
			// leaving both exact versions on disk for the next repair attempt.
			log.Printf("Rollback suppressed because the unhealthy replacement could not be proven stopped: %v", terminateErr)
			return
		}
		if rbErr := rollbackAndRelaunch(p.target, backup, oldSize, oldSHA256, p.args, restartDir, p.httpPort); rbErr != nil {
			log.Printf("Rollback failed: %v", rbErr)
			return
		}
		log.Printf("Previous version restored")
		return
	}
	if err := selfupdate.AcceptHealth(healthPath); err != nil {
		// The update is healthy; retaining .old is safer than rolling it back.
		// A later normal startup will remove the backup.
		log.Printf("Update healthy but rollback-backup acknowledgement failed: %v", err)
	} else {
		healthAccepted = true
	}
	// Success. The accepted replacement removes the rollback backup after this
	// watchdog releases the per-install update lock and exits.
	log.Printf("Update v%s applied", p.version)
}

func rollbackAndRelaunch(target, backup string, expectedSize int64, expectedSHA256 string, args []string, workDir string, httpPort ...int) error {
	if err := selfupdate.VerifyRollbackBackup(target, backup, expectedSize, expectedSHA256); err != nil {
		return fmt.Errorf("verify rollback backup: %w", err)
	}
	if err := selfupdate.RollbackFiles(target, backup); err != nil {
		if !selfupdate.IsCommittedError(err) {
			return err
		}
		log.Printf("Rollback durability warning: %v", err)
	}
	return relaunchVerifiedExecutable(target, expectedSize, expectedSHA256, args, workDir, httpPort...)
}

func relaunchVerifiedExecutable(target string, expectedSize int64, expectedSHA256 string, args []string, workDir string, httpPort ...int) error {
	if err := selfupdate.VerifyExecutable(target, expectedSize, expectedSHA256); err != nil {
		return fmt.Errorf("verify executable before relaunch: %w", err)
	}
	cmd := exec.Command(target, args...)
	cmd.Dir = workDir
	cmd.SysProcAttr = updaterRelaunchSysProcAttr()
	port := 0
	if len(httpPort) > 0 {
		port = httpPort[0]
	}
	cmd.Env = withHostRestartGateBypass(withUpdateHTTPPortEnv(os.Environ(), port))
	return cmd.Start()
}

func reserveHealthPath(target string) (string, error) {
	return reserveHealthPathWithCreateTemp(target, os.CreateTemp)
}

func reserveHealthPathWithCreateTemp(target string, createTemp func(string, string) (*os.File, error)) (string, error) {
	dir, err := selfupdate.PrepareArtifactDirectory(target)
	if err != nil {
		return "", err
	}
	keepDirectory := false
	defer func() {
		if !keepDirectory {
			_ = selfupdate.RemoveArtifactDirectoryIfEmpty(target)
		}
	}()
	f, err := createTemp(dir, selfupdate.HealthMarkerPrefix(filepath.Base(target))+"*")
	if err != nil {
		return "", fmt.Errorf("create update health marker: %w", err)
	}
	name := f.Name()
	if err := selfupdate.ValidateArtifactPath(target, name, selfupdate.ArtifactHealth); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if err := os.Remove(name); err != nil {
		return "", err
	}
	// The returned path is intentionally absent; its parent must remain until
	// the replacement child creates the ready/accepted health files.
	keepDirectory = true
	return name, nil
}

func removeHealthFiles(healthPath string) {
	_ = os.Remove(healthPath)
	_ = os.Remove(selfupdate.HealthInfoPath(healthPath))
	_ = os.Remove(selfupdate.HealthAcceptedPath(healthPath))
}

func signalUpdateHealthy(healthPath, version string) {
	if healthPath == "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	healthPath = filepath.Clean(healthPath)
	if err := validateHostUpdateHealthPath(exe, healthPath); err != nil {
		log.Printf("Ignoring invalid update health marker path")
		return
	}
	if err := selfupdate.WriteHealthReady(healthPath, version, os.Getpid()); err != nil {
		log.Printf("Unable to write update health marker: %v", err)
	}
}

func validateHostUpdateHealthPath(executable, healthPath string) error {
	kind, err := desktopPackageType(executable, runtime.GOOS)
	if err != nil {
		return err
	}
	if kind == "app" {
		return selfupdate.ValidateBundleHealthPath(executable, healthPath)
	}
	if err := selfupdate.ValidateArtifactPath(executable, healthPath, selfupdate.ArtifactHealth); err == nil {
		return nil
	}
	return selfupdate.ValidateLegacyArtifactPath(executable, healthPath, selfupdate.ArtifactHealth)
}
