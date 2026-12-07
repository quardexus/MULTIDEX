// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

// Package atomicfs contains filesystem mutations whose completion semantics
// are kept consistent across supported operating systems.
package atomicfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const (
	renameHelperArg       = "--multidex-atomic-rename-helper"
	renameHelperParentEnv = "MULTIDEX_ATOMIC_RENAME_PARENT"
	// The helper is a disposable copy of the host executable, and the host can
	// live on an SMB share: before the helper reaches its rename it has to page
	// a ~30 MB image over the network. Live agent installs on a busy SMB host
	// have exceeded the old 30-second budget before the helper reached init;
	// the immediately repeated repair then succeeded from the warm image. Give
	// one cold image load a full minute. A locked tree still returns promptly
	// from the helper (and is covered by TestRenameRejectsLockedTreeWithinDeadline),
	// while the context continues to bound a genuinely wedged redirector.
	renameTimeout  = 60 * time.Second
	renameAttempts = 6
)

func init() {
	if len(os.Args) != 4 || os.Args[1] != renameHelperArg || os.Getenv(renameHelperParentEnv) == "" {
		return
	}
	if err := runRenameHelper(os.Args[2], os.Args[3]); err != nil {
		_, _ = fmt.Fprint(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Rename atomically moves oldPath to newPath. Windows network redirectors can
// wait indefinitely inside a directory rename when a descendant is open
// without FILE_SHARE_DELETE. The mutation therefore runs in a disposable
// copy of this process. Killing it at the deadline guarantees that no rename
// can complete after this function has returned.
func Rename(oldPath, newPath string) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate rename helper: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < renameAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), renameTimeout)
		cmd := exec.CommandContext(ctx, executable, renameHelperArg, oldPath, newPath)
		cmd.Env = renameHelperEnvironment()
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: windows.CREATE_NO_WINDOW,
		}
		output, runErr := cmd.CombinedOutput()
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		cancel()

		state, stateErr := inspectRenameState(oldPath, newPath)
		if stateErr != nil {
			return stateErr
		}
		switch state {
		case renameCompleted:
			return nil
		case renameInconsistent:
			return fmt.Errorf("rename left an inconsistent filesystem state: old and new paths have the same existence state")
		}

		lastErr = helperError(runErr, output)
		if timedOut {
			return fmt.Errorf("rename did not complete within %s: %w", renameTimeout, lastErr)
		}
		if attempt+1 < renameAttempts {
			time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
		}
	}
	return lastErr
}

func runRenameHelper(oldPath, newPath string) error {
	expectedParent, err := strconv.Atoi(os.Getenv(renameHelperParentEnv))
	if err != nil || expectedParent <= 0 || os.Getppid() != expectedParent {
		return errors.New("rename helper parent validation failed")
	}
	if err := validateParentExecutable(uint32(expectedParent)); err != nil {
		return fmt.Errorf("rename helper parent validation failed: %w", err)
	}
	oldName, err := windows.UTF16PtrFromString(oldPath)
	if err != nil {
		return err
	}
	newName, err := windows.UTF16PtrFromString(newPath)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(oldName, newName, windows.MOVEFILE_WRITE_THROUGH)
}

func validateParentExecutable(parentPID uint32) error {
	currentPath, err := os.Executable()
	if err != nil {
		return err
	}
	parentPath, err := processExecutable(parentPID)
	if err != nil {
		return err
	}
	currentInfo, err := os.Stat(currentPath)
	if err != nil {
		return err
	}
	parentInfo, err := os.Stat(parentPath)
	if err != nil {
		return err
	}
	if !os.SameFile(currentInfo, parentInfo) {
		return errors.New("parent executable does not match helper executable")
	}
	return nil
}

func processExecutable(pid uint32) (string, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)

	buffer := make([]uint16, 32768)
	size := uint32(len(buffer))
	if err := windows.QueryFullProcessImageName(handle, 0, &buffer[0], &size); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buffer[:size]), nil
}

func renameHelperEnvironment() []string {
	prefix := renameHelperParentEnv + "="
	environment := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if !strings.EqualFold(entry[:environmentKeyEnd(entry)], prefix) {
			environment = append(environment, entry)
		}
	}
	return append(environment, prefix+strconv.Itoa(os.Getpid()))
}

func environmentKeyEnd(entry string) int {
	if separator := strings.IndexByte(entry, '='); separator >= 0 {
		return separator + 1
	}
	return len(entry)
}

type renameState uint8

const (
	renameRejected renameState = iota
	renameCompleted
	renameInconsistent
)

func inspectRenameState(oldPath, newPath string) (renameState, error) {
	oldExists, err := pathExists(oldPath)
	if err != nil {
		return renameInconsistent, fmt.Errorf("inspect old rename path: %w", err)
	}
	newExists, err := pathExists(newPath)
	if err != nil {
		return renameInconsistent, fmt.Errorf("inspect new rename path: %w", err)
	}
	switch {
	case !oldExists && newExists:
		return renameCompleted, nil
	case oldExists && !newExists:
		return renameRejected, nil
	default:
		return renameInconsistent, nil
	}
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func helperError(runErr error, output []byte) error {
	message := strings.TrimSpace(string(output))
	if message != "" {
		return errors.New(message)
	}
	if runErr != nil {
		return runErr
	}
	return errors.New("rename helper rejected the operation")
}
