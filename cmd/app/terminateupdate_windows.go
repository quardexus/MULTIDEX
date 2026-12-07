// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type trackedUpdateJob struct {
	job  windows.Handle
	root windows.Handle
}

// updateProcessJobs tracks replacement trees from the moment they start. A
// job has no kill-on-close flag: releasing a healthy child is harmless, while
// TerminateJobObject explicitly and atomically targets an unhealthy tree.
var updateProcessJobs sync.Map // map[*exec.Cmd]*trackedUpdateJob

// trackUpdateProcessTree is called immediately after Start. notBefore and the
// exact image path protect the initial numeric OpenProcess lookup from PID
// reuse before the stable root handle is captured.
func trackUpdateProcessTree(cmd *exec.Cmd, expectedImage string, notBefore time.Time) bool {
	if cmd == nil || cmd.Process == nil || expectedImage == "" {
		return false
	}
	root, err := windows.OpenProcess(
		windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_SET_QUOTA,
		false,
		uint32(cmd.Process.Pid),
	)
	if err != nil {
		return false
	}
	keepRoot := false
	defer func() {
		if !keepRoot {
			_ = windows.CloseHandle(root)
		}
	}()
	created, err := windowsProcessCreationTime(root)
	if err != nil || created < notBefore.UnixNano() {
		return false
	}
	image, err := windowsProcessImagePath(root)
	if err != nil || !sameWindowsProcessImage(image, expectedImage) {
		return false
	}
	if event, err := windows.WaitForSingleObject(root, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
		return false
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return false
	}
	if err := windows.AssignProcessToJobObject(job, root); err != nil {
		_ = windows.CloseHandle(job)
		return false
	}
	updateProcessJobs.Store(cmd, &trackedUpdateJob{job: job, root: root})
	keepRoot = true
	return true
}

func releaseUpdateProcessTree(cmd *exec.Cmd) {
	if value, ok := updateProcessJobs.LoadAndDelete(cmd); ok {
		tracked := value.(*trackedUpdateJob)
		_ = windows.CloseHandle(tracked.job)
		_ = windows.CloseHandle(tracked.root)
	}
}

// terminateUpdateProcess never acts on a numeric PID alone. Registered helper
// launches are terminated through their exact Windows job, including inherited
// descendants after the root exits. The compatibility fallback uses Go's
// original os.Process handle; after Wait has consumed it, Kill returns
// os.ErrProcessDone instead of looking up a potentially reused PID.
func terminateUpdateProcess(cmd *exec.Cmd, exitCh <-chan error, grace time.Duration) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("replacement process identity is unavailable")
	}
	if value, ok := updateProcessJobs.LoadAndDelete(cmd); ok {
		tracked := value.(*trackedUpdateJob)
		defer windows.CloseHandle(tracked.job)
		defer windows.CloseHandle(tracked.root)
		if err := windows.TerminateJobObject(tracked.job, 1); err != nil {
			return fmt.Errorf("terminate replacement job: %w", err)
		}
		return waitForTerminatedUpdateJob(tracked.job, grace)
	}
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("terminate replacement process: %w", err)
	}
	return waitForUpdateExitChannel(exitCh, grace)
}

func windowsProcessImagePath(handle windows.Handle) (string, error) {
	buffer := make([]uint16, 32768)
	size := uint32(len(buffer))
	if err := windows.QueryFullProcessImageName(handle, 0, &buffer[0], &size); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buffer[:size]), nil
}

func sameWindowsProcessImage(actual, expected string) bool {
	actual, actualErr := filepath.Abs(actual)
	expected, expectedErr := filepath.Abs(expected)
	if actualErr != nil || expectedErr != nil {
		return false
	}
	actualInfo, actualErr := os.Stat(actual)
	expectedInfo, expectedErr := os.Stat(expected)
	if actualErr == nil && expectedErr == nil {
		return os.SameFile(actualInfo, expectedInfo)
	}
	return strings.EqualFold(filepath.Clean(actual), filepath.Clean(expected))
}

type updateJobAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

func waitForTerminatedUpdateJob(job windows.Handle, grace time.Duration) error {
	deadline := time.Now().Add(boundedUpdateTerminationGrace(grace))
	for {
		var accounting updateJobAccounting
		err := windows.QueryInformationJobObject(
			job,
			windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&accounting)),
			uint32(unsafe.Sizeof(accounting)),
			nil,
		)
		if err != nil {
			return fmt.Errorf("confirm replacement job termination: %w", err)
		}
		if accounting.ActiveProcesses == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("replacement process tree did not terminate")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func waitForUpdateExitChannel(exitCh <-chan error, grace time.Duration) error {
	grace = boundedUpdateTerminationGrace(grace)
	if exitCh == nil {
		return errors.New("replacement exit cannot be confirmed")
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-exitCh:
		return nil
	case <-timer.C:
		return errors.New("replacement process did not exit")
	}
}

// boundedUpdateTerminationGrace honours the grace its caller asks for: the
// caller's rollback stays suppressed until termination is proven, so silently
// shortening the wait turns a slow-exiting replacement into an unrecoverable
// installation. The absolute ceiling only keeps a malformed value from
// stalling the helper indefinitely.
func boundedUpdateTerminationGrace(grace time.Duration) time.Duration {
	switch {
	case grace <= 0:
		return 5 * time.Second
	case grace > 30*time.Second:
		return 30 * time.Second
	default:
		return grace
	}
}
