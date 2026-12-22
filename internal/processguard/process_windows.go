//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package processguard

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func configureCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED}
}

// resumeCommand lets the suspended command run once it belongs to the job.
func resumeCommand(process *os.Process) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	if err = windows.Thread32First(snapshot, &entry); err != nil {
		return err
	}
	for {
		if entry.OwnerProcessID == uint32(process.Pid) {
			thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if err != nil {
				return err
			}
			defer windows.CloseHandle(thread)
			previous, err := windows.ResumeThread(thread)
			if err != nil {
				return err
			}
			if previous != 1 {
				return errors.New("primary thread was not suspended exactly once")
			}
			return nil
		}
		if err = windows.Thread32Next(snapshot, &entry); err != nil {
			return fmt.Errorf("find suspended primary thread: %w", err)
		}
	}
}

func guardCommand(process *os.Process) (stop func() error, closeGuard func(), err error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = windows.CloseHandle(job)
		}
	}()
	if err = KillOnClose(job); err != nil {
		return nil, nil, err
	}
	handle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(process.Pid))
	if err != nil {
		return nil, nil, err
	}
	defer windows.CloseHandle(handle)
	if err = windows.AssignProcessToJobObject(job, handle); err != nil {
		return nil, nil, err
	}
	stop = func() error {
		if err := windows.TerminateJobObject(job, 1); err != nil {
			return err
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			active, err := ActiveProcesses(job)
			if err != nil {
				return err
			}
			if active == 0 {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%d processes did not exit", active)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return stop, func() { _ = windows.CloseHandle(job) }, nil
}
