// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/selfupdate"
)

// A Debian installation lives in root-owned /usr/lib/multidex, so it updates
// from its own signed .deb through the system package manager: pkexec asks
// for the administrator password once, dpkg keeps owning every file, and the
// host restarts into the version dpkg then reports as installed.

const debPackageName = "multidex"

var errDebInstallNotAuthorized = errors.New("installation was not authorized")

func debUpdateFilename(version, platform string) string {
	return "multidex-app_" + version + "_linux_" + strings.TrimPrefix(platform, "linux-") + ".deb"
}

var (
	// The package is staged in the user's cache: the installation directory is
	// not writable, and the portable update namespace belongs to portable
	// executables only.
	debUpdateStagingDirectory = func() (string, error) {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(cache, "multidex", "package-update"), nil
	}
	debInstallPackage = func(ctx context.Context, packagePath string) error {
		// apt resolves any new dependency and waits for a package manager that
		// is already running; pkexec shows the desktop's own administrator
		// prompt and exits 126/127 when it is dismissed or fails.
		cmd := exec.CommandContext(ctx, "pkexec", "/usr/bin/apt-get", "-o", "DPkg::Lock::Timeout=120",
			"install", "-y", "--no-install-recommends", packagePath)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && (exit.ExitCode() == 126 || exit.ExitCode() == 127) {
				return errDebInstallNotAuthorized
			}
			// apt's last line names the failure; without any output (pkexec
			// itself is missing) the start error does.
			detail := err.Error()
			if lines := strings.Split(strings.TrimSpace(output.String()), "\n"); lines[len(lines)-1] != "" {
				detail = strings.TrimSpace(lines[len(lines)-1])
			}
			return fmt.Errorf("package installation failed: %s", detail)
		}
		return nil
	}
	debInstalledVersion = func() (string, error) {
		out, err := exec.Command("dpkg-query", "-W", "-f=${Version}", debPackageName).Output()
		return strings.TrimSpace(string(out)), err
	}
)

func runDebUpdateDownload(ctx context.Context, runID uint64, restart func(), publish func(string, interface{}), manifest selfupdate.Manifest, executable string, observe func(string, string)) {
	staged := ""
	terminalStage, terminalError := "", ""
	defer func() {
		if staged != "" {
			if err := selfupdate.RemoveStagedDownload(staged); err != nil {
				log.Printf("Unable to remove staged package update: %v", err)
			}
		}
		finishUpdateDownload(runID)
		if observe != nil && terminalStage != "" {
			observe(terminalStage, terminalError)
		}
	}()
	emit := func(stage string, extra map[string]interface{}) {
		if stage == "error" || stage == "cancelled" {
			terminalStage = stage
			if stage == "error" {
				terminalStage = "failed"
				terminalError, _ = extra["error"].(string)
			}
		} else if observe != nil {
			observe(stage, "")
		}
		payload := map[string]interface{}{"stage": stage, "version": manifest.Version}
		for key, value := range extra {
			payload[key] = value
		}
		if publish != nil {
			publish("self_update", payload)
		}
	}
	fail := func(err error) {
		log.Printf("Package update failed: %v", err)
		emit("error", map[string]interface{}{"error": err.Error()})
	}
	dir, err := debUpdateStagingDirectory()
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err != nil {
		fail(fmt.Errorf("prepare package download: %w", err))
		return
	}
	emit("downloading", map[string]interface{}{"done": int64(0), "total": manifest.Size})
	var progress downloadProgressThrottle
	// apt-get reads a local package only from an absolute path ending in .deb;
	// any other argument is looked up as a package name.
	staged, err = selfupdate.DownloadVerifiedPackage(ctx, manifest, dir, debPackageName+"-*.deb", func(done, total int64) {
		if progress.allow(done, total) {
			emit("downloading", map[string]interface{}{"done": done, "total": total})
		}
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			emit("cancelled", nil)
		} else {
			fail(err)
		}
		return
	}
	if ctx.Err() != nil {
		emit("cancelled", nil)
		return
	}
	// From here the system package manager owns the change; it is not
	// cancelled with the download context.
	emit("installing", nil)
	if err := debInstallPackage(context.Background(), staged); err != nil {
		fail(err)
		return
	}
	if installed, err := debInstalledVersion(); err != nil || installed != manifest.Version {
		fail(fmt.Errorf("dpkg reports %q after installing %s", installed, manifest.Version))
		return
	}
	emit("launching", nil)
	if !claimPendingUpdate(runID, &pendingUpdate{
		target: executable, version: manifest.Version, deb: true,
		args: currentHostRestartArgs(), workDir: initialWorkingDirectory,
	}) {
		// The new version is installed; it starts with the next launch.
		emit("cancelled", nil)
		return
	}
	log.Printf("Debian package v%s installed; restarting host", manifest.Version)
	restart()
}

// The installed executable already belongs to the new package; the stopping
// host only starts it with the same arguments and HTTP port.
func applyPendingDebUpdate(p *pendingUpdate) {
	cmd := exec.Command(p.target, p.args...)
	cmd.Dir = resolveUpdateRestartDirectory(p.workDir, p.target)
	cmd.SysProcAttr = updaterRelaunchSysProcAttr()
	cmd.Env = withHostRestartGateBypass(withUpdateHTTPPortEnv(os.Environ(), p.httpPort))
	if err := cmd.Start(); err != nil {
		log.Printf("Relaunch after package update failed: %v", err)
	}
}
