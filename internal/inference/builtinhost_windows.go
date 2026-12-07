// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package inference

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/quardexus/multidex/internal/engineprofile"
	"golang.org/x/sys/windows"
)

func isEngineAddressInUse(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE)
}

const (
	engineWebView2ProfileEnv       = "WEBVIEW2_USER_DATA_FOLDER"
	engineWebView2ProfileMarkerEnv = "MULTIDEX_ENGINE_WEBVIEW2_USER_DATA_FOLDER"
	webView2AdditionalArgsEnv      = "WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS"
	createSuspended                = 0x00000004
)

func windowsEnvValue(env []string, name string) string {
	value := ""
	for _, entry := range env {
		key, current, found := strings.Cut(entry, "=")
		if found && strings.EqualFold(key, name) {
			value = current
		}
	}
	return value
}

func replaceWindowsEnv(env []string, name, value string) []string {
	clean := make([]string, 0, len(env)+1)
	for _, entry := range env {
		key, _, found := strings.Cut(entry, "=")
		if found && strings.EqualFold(key, name) {
			continue
		}
		clean = append(clean, entry)
	}
	if value != "" {
		clean = append(clean, name+"="+value)
	}
	return clean
}

// configureEngineWindowProc detaches the engine-window subprocess from the
// parent console and, unless MULTIDEX_ENGINE_WINDOW=visible, marks the
// process to start with its window hidden: Windows applies STARTUPINFO's
// SW_HIDE to the child's first ShowWindow call, so the webview window never
// appears — no flash, and the engine keeps computing (Chromium only skips
// painting for hidden windows, not workers).
func configureEngineWindowProc(cmd *exec.Cmd, requireIsolatedProfile bool) error {
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	} else {
		env = append([]string(nil), env...)
	}
	engineProfile := strings.TrimSpace(windowsEnvValue(env, engineWebView2ProfileMarkerEnv))
	guiProfile := strings.TrimSpace(windowsEnvValue(env, engineWebView2ProfileEnv))
	runtimeDirectory := strings.TrimSpace(windowsEnvValue(env, engineprofile.RuntimeDirectoryEnv))
	if runtimeDirectory == "" {
		if requireIsolatedProfile {
			return fmt.Errorf("%s is not configured", engineprofile.RuntimeDirectoryEnv)
		}
	} else {
		if !filepath.IsAbs(runtimeDirectory) {
			return fmt.Errorf("%s must be an absolute path", engineprofile.RuntimeDirectoryEnv)
		}
		runtimeDirectory = filepath.Clean(runtimeDirectory)
		info, err := os.Stat(runtimeDirectory)
		if err != nil {
			return fmt.Errorf("inspect built-in engine runtime directory: %w", err)
		}
		if !info.IsDir() {
			return errors.New("built-in engine runtime path is not a directory")
		}
		cmd.Dir = runtimeDirectory
	}
	if engineProfile != "" {
		if !filepath.IsAbs(engineProfile) {
			return fmt.Errorf("%s must be an absolute path", engineWebView2ProfileMarkerEnv)
		}
		engineProfile = filepath.Clean(engineProfile)
		if guiProfile != "" && strings.EqualFold(filepath.Clean(guiProfile), engineProfile) {
			return errors.New("built-in engine WebView2 profile is not isolated from the main GUI")
		}
		env = replaceWindowsEnv(env, engineWebView2ProfileEnv, engineProfile)
	} else if requireIsolatedProfile {
		return fmt.Errorf("%s is not configured", engineWebView2ProfileMarkerEnv)
	}
	// The inference child must not inherit arbitrary Chromium switches from
	// the GUI environment. In particular, GPU/blocklist flags would make the
	// typed adapter recovery path untrustworthy.
	env = replaceWindowsEnv(env, webView2AdditionalArgsEnv, "")
	cmd.Env = env

	attr := &syscall.SysProcAttr{CreationFlags: 0x00000200 | 0x08000000 | createSuspended} // CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW | CREATE_SUSPENDED
	if os.Getenv("MULTIDEX_ENGINE_WINDOW") != "visible" {
		attr.HideWindow = true
	}
	cmd.SysProcAttr = attr
	return nil
}

// resumeEngineWindowProcess is called only after attachAgentCommandProcess
// has assigned the suspended primary process to its kill-on-close Job. The
// primary thread is the sole thread that can exist before the resume, so its
// future WebView2 browser/GPU descendants are born inside the same Job.
func resumeEngineWindowProcess(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("built-in engine process was not started")
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	if err := windows.Thread32First(snapshot, &entry); err != nil {
		return err
	}
	for {
		if entry.OwnerProcessID == uint32(cmd.Process.Pid) {
			thread, openErr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if openErr != nil {
				return openErr
			}
			defer windows.CloseHandle(thread)
			for resumeCount := 0; resumeCount < 16; resumeCount++ {
				previous, resumeErr := windows.ResumeThread(thread)
				if resumeErr != nil {
					return resumeErr
				}
				switch previous {
				case 0:
					return errors.New("built-in engine primary thread ran before Job assignment")
				case 1:
					return nil
				}
			}
			return errors.New("built-in engine primary thread suspend count is unexpectedly high")
		}
		if err := windows.Thread32Next(snapshot, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				return fmt.Errorf("primary thread for built-in engine process %d was not found", cmd.Process.Pid)
			}
			return err
		}
	}
}

func configuredEngineWindowProfile(cmd *exec.Cmd) string {
	if cmd == nil {
		return ""
	}
	return strings.TrimSpace(windowsEnvValue(cmd.Env, engineWebView2ProfileEnv))
}

func engineProfileLockOwned(profile string) (bool, error) {
	return engineprofile.ProfileOwned(profile)
}

// waitEngineProfileRelease never creates, deletes, or copies profile data. It
// only probes WebView2's existing lockfile with exclusive sharing so a new
// child cannot silently join a foreign browser/GPU process collection.
func waitEngineProfileRelease(profile string, stop <-chan struct{}, timeout time.Duration) error {
	if strings.TrimSpace(profile) == "" {
		return errors.New("built-in engine WebView2 profile is not configured")
	}
	deadline := time.Now().Add(timeout)
	for {
		owned, err := engineProfileLockOwned(profile)
		if err != nil {
			return fmt.Errorf("probe built-in engine WebView2 profile ownership: %w", err)
		}
		if !owned {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf(
				"%w: built-in engine WebView2 profile is still owned by another process; close the older Multidex instance and retry",
				ErrBuiltinEngineProfileInUse,
			)
		}
		timer := time.NewTimer(hostedEnginePortRetryInterval)
		select {
		case <-stop:
			timer.Stop()
			return context.Canceled
		case <-timer.C:
		}
	}
}
