// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"time"

	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/selfupdate"
)

// Bundle preparation owns a separate installation lock and private namespace
// outside the signed .app. A DMG never enters the portable executable path.
func runBundleUpdateDownload(ctx context.Context, runID uint64, restart func(), publish func(string, interface{}), manifest selfupdate.Manifest, options selfupdate.BundleUpdateOptions, observe func(string, string)) {
	run := &updateRun{id: runID, version: manifest.Version, size: manifest.Size, publish: publish, observe: observe}
	var prepared *selfupdate.BundleUpdate
	handedOver := false
	defer func() {
		if prepared != nil && !handedOver {
			if err := prepared.DiscardStaged(); err != nil {
				log.Printf("Bundle update staging cleanup failed: %v", err)
			}
			if err := prepared.Close(); err != nil {
				log.Printf("Bundle update lock release failed: %v", err)
			}
		}
		run.finish()
	}()

	run.startDownload()
	var err error
	prepared, err = selfupdate.PrepareBundleUpdate(ctx, manifest, options, run.downloaded)
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		run.cancelled("during the download")
		return
	}
	if err != nil {
		run.fail(err)
		return
	}
	if !run.showRestart(ctx) {
		run.cancelled("before the restart")
		return
	}
	if !claimPendingUpdate(runID, &pendingUpdate{
		target: prepared.Executable(), version: manifest.Version, bundle: prepared,
		args: currentHostRestartArgs(), workDir: initialWorkingDirectory,
	}) {
		run.cancelled("because the host is already stopping")
		return
	}
	handedOver = true
	log.Printf("Verified application bundle v%s staged; stopping host to apply", manifest.Version)
	restart()
}

// The old process remains the watchdog until the exact replacement PID and
// version acknowledge readiness. Only that acknowledgement permits cleanup of
// the old signed bundle; uncertain termination retains both complete copies.
func applyPendingBundleUpdate(p *pendingUpdate) {
	u := p.bundle
	beforeActivation := true
	defer func() {
		if beforeActivation {
			if err := u.DiscardStaged(); err != nil {
				log.Printf("Unable to discard prepared bundle update: %v", err)
			}
		}
		if err := u.Close(); err != nil {
			log.Printf("Unable to release bundle update lock: %v", err)
		}
	}()
	restartDir := resolveUpdateRestartDirectory(p.workDir, p.target)
	relaunchCurrent := func() {
		if err := u.VerifyCurrent(); err != nil {
			log.Printf("Current bundle failed relaunch verification: %v", err)
			return
		}
		cmd := exec.Command(p.target, p.args...)
		cmd.Dir = restartDir
		cmd.SysProcAttr = updaterRelaunchSysProcAttr()
		cmd.Env = withHostRestartGateBypass(withUpdateHTTPPortEnv(os.Environ(), p.httpPort))
		if err := cmd.Start(); err != nil {
			log.Printf("Relaunch of the current application bundle failed: %v", err)
		}
	}
	rollback := func() {
		if err := u.Rollback(); err != nil {
			if !selfupdate.IsCommittedError(err) {
				log.Printf("Application bundle rollback failed; both versions retained: %v", err)
				return
			}
			log.Printf("Application bundle rollback durability warning: %v", err)
		}
		relaunchCurrent()
	}
	if err := u.VerifyCurrent(); err != nil {
		log.Printf("Current bundle changed before activation: %v", err)
		return
	}
	inference.CloseBuiltinHost()
	if err := u.Activate(); err != nil {
		if !selfupdate.IsCommittedError(err) {
			log.Printf("Application bundle activation failed: %v", err)
			relaunchCurrent()
			return
		}
		log.Printf("Application bundle activation durability warning: %v", err)
	}
	beforeActivation = false
	if err := u.VerifyActivated(); err != nil {
		log.Printf("Activated application bundle failed verification: %v", err)
		rollback()
		return
	}
	healthPath := u.HealthPath()
	if err := selfupdate.ValidateBundleHealthPath(p.target, healthPath); err != nil {
		log.Printf("Bundle update health handoff is invalid: %v", err)
		rollback()
		return
	}
	healthAccepted := false
	defer func() {
		if !healthAccepted {
			removeHealthFiles(healthPath)
		}
	}()
	cmd := exec.Command(p.target, p.args...)
	cmd.Dir = restartDir
	cmd.SysProcAttr = updaterRelaunchSysProcAttr()
	cmd.Env = withHostRestartGateBypass(withUpdateHTTPPortEnv(append(os.Environ(), selfupdate.HealthEnv+"="+healthPath), p.httpPort))
	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		log.Printf("Start of updated application bundle failed: %v", err)
		rollback()
		return
	}
	if !trackUpdateProcessTree(cmd, p.target, startedAt) {
		log.Printf("Bundle replacement identity could not be pinned; rollback requires proof it stopped")
	}
	defer releaseUpdateProcessTree(cmd)
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
		close(exitCh)
	}()
	if err := selfupdate.WaitVerifiedHealth(healthPath, exitCh, 120*time.Second, 2*time.Second, p.version, cmd.Process.Pid); err != nil {
		log.Printf("Updated application bundle failed health check: %v", err)
		if err := terminateUpdateProcess(cmd, exitCh, 15*time.Second); err != nil {
			log.Printf("Bundle rollback deferred because replacement termination is unconfirmed: %v", err)
			return
		}
		rollback()
		return
	}
	if err := selfupdate.AcceptHealth(healthPath); err != nil {
		log.Printf("Updated application bundle is healthy; backup acceptance failed and old bundle is retained: %v", err)
		return
	}
	healthAccepted = true
	log.Printf("Application bundle v%s applied and healthy", p.version)
}
