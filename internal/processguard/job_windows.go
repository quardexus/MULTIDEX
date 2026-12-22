//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package processguard

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

type jobAccounting struct {
	TotalUserTime, TotalKernelTime, PeriodUserTime, PeriodKernelTime          int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TerminatedProcesses uint32
}

// KillOnClose makes Windows end the job's processes when its last handle closes.
func KillOnClose(job windows.Handle) error {
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	return setJob(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
}

// ActiveProcesses counts the job's processes that still run.
func ActiveProcesses(job windows.Handle) (uint32, error) {
	var accounting jobAccounting
	err := queryJob(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)))
	return accounting.ActiveProcesses, err
}

// setJob keeps info's target in place when the stack grows during the call.
//
//go:uintptrescapes
func setJob(job windows.Handle, class uint32, info uintptr, size uint32) error {
	_, err := windows.SetInformationJobObject(job, class, info, size)
	return err
}

// queryJob is the same for the answer that Windows writes.
//
//go:uintptrescapes
func queryJob(job windows.Handle, class int32, info uintptr, size uint32) error {
	return windows.QueryInformationJobObject(job, class, info, size, nil)
}
