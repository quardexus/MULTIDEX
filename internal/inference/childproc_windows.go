//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	createNewConsole = 0x00000010
	createNoWindow   = 0x08000000
)

// configureAgentCommand keeps CLI providers and compiler subprocesses in the
// background while retaining their stdin/stdout/stderr pipes.
func configureAgentCommand(cmd *exec.Cmd) {
	attr := cmd.SysProcAttr
	if attr == nil {
		attr = &syscall.SysProcAttr{}
	}
	attr.HideWindow = true
	attr.CreationFlags |= createNoWindow
	cmd.SysProcAttr = attr
}

// configureAgyCommand gives Antigravity a dedicated hidden console that its
// direct helpers (the Playwright node probe) inherit. The console window that
// actually flashed belongs to a grandchild of agy's console-less background
// updater, which no flag here can reach; that is why agy is additionally
// started on a hidden desktop (agentlaunch_windows.go).
func configureAgyCommand(cmd *exec.Cmd) {
	configureAgentCommand(cmd)
	cmd.SysProcAttr.CreationFlags &^= createNoWindow
	cmd.SysProcAttr.CreationFlags |= createNewConsole
}

type windowsAgentCommandGuard struct {
	mu  sync.Mutex
	job windows.Handle
}

type agentJobAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

func attachAgentCommandProcess(process *os.Process) (agentCommandGuard, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create command job: %w", err)
	}
	closeJob := true
	defer func() {
		if closeJob {
			_ = windows.CloseHandle(job)
		}
	}()

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		return nil, fmt.Errorf("set command job limits: %w", err)
	}

	handle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		uint32(process.Pid),
	)
	if err != nil {
		return nil, fmt.Errorf("open command process %d: %w", process.Pid, err)
	}
	defer windows.CloseHandle(handle)
	if err = windows.AssignProcessToJobObject(job, handle); err != nil {
		return nil, fmt.Errorf("assign command process %d to job: %w", process.Pid, err)
	}

	closeJob = false
	return &windowsAgentCommandGuard{job: job}, nil
}

func (g *windowsAgentCommandGuard) terminateAndWait(timeout time.Duration) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job == 0 {
		return nil
	}
	if err := windows.TerminateJobObject(g.job, 1); err != nil {
		return err
	}
	return g.waitForExitLocked(timeout)
}

// waitForExit gives a closing native WebView's browser cohort time to flush
// its profile. It never signals a process; the existing Job remains the
// exact-owned forced-termination backstop when the bounded grace expires.
func (g *windowsAgentCommandGuard) waitForExit(timeout time.Duration) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job == 0 {
		return nil
	}
	return g.waitForExitLocked(timeout)
}

func (g *windowsAgentCommandGuard) waitForExitLocked(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		var info agentJobAccountingInformation
		if err := windows.QueryInformationJobObject(
			g.job,
			windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
			nil,
		); err != nil {
			return err
		}
		if info.ActiveProcesses == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d command processes still active after %s", info.ActiveProcesses, timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (g *windowsAgentCommandGuard) close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.job == 0 {
		return nil
	}
	err := windows.CloseHandle(g.job)
	g.job = 0
	return err
}
