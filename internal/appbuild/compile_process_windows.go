//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/quardexus/multidex/internal/installer"
	"golang.org/x/sys/windows"
)

func configureCompilerCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED}
}

// CreateProcess rejects a long current directory even with a \\?\ prefix.
// cmd/go also sets that directory when spawning compile/link, so -C alone
// cannot fix it. Build a verified, disposable copy without changing process
// cwd, drive mappings or adding junctions to the persistent artifact store.
func prepareGoBuildDirectory(ctx context.Context, a Artifact) (string, func() error, error) {
	// Windows process creation can itself stall before returning a process
	// handle when the parent's TMP/TEMP exceeds MAX_PATH. A child-specific
	// environment cannot repair that host condition; return before starting.
	if len(utf16.Encode([]rune(os.Getenv("TMP")))) >= windows.MAX_PATH || len(utf16.Encode([]rune(os.Getenv("TEMP")))) >= windows.MAX_PATH {
		return "", nil, errors.New("Windows cannot start the Go toolchain while the host TMP or TEMP exceeds 259 characters; use a shorter host temporary directory")
	}
	if len(utf16.Encode([]rune(a.TreeDir))) < 248 {
		return a.TreeDir, func() error { return nil }, nil
	}
	tempRoot, err := managedGoTempRoot()
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(tempRoot, "mdx-go-")
	if err != nil {
		return "", nil, err
	}
	if len(utf16.Encode([]rune(dir))) >= 248 {
		return "", nil, errors.Join(errors.New("temporary Go directory exceeds the Windows working-directory limit"), os.Remove(dir))
	}
	if err := copyIndexedTree(ctx, a.TreeDir, dir, a.Files); err != nil {
		return "", nil, errors.Join(err, os.RemoveAll(dir))
	}
	finish := func() (resultErr error) {
		defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(dir)) }()
		if err := checkContext(ctx); err != nil {
			return err
		}
		// Only the managed compiler's known outputs return to the candidate.
		// Missing outputs also propagate after a failed compilation, so an old
		// EXE cannot survive as if it belonged to the edited source.
		names := []string{"go.mod", "go.sum"}
		for _, output := range a.Manifest.Executable {
			names = append(names, output)
		}
		for _, name := range names {
			source := filepath.Join(dir, filepath.FromSlash(name))
			target := filepath.Join(a.TreeDir, filepath.FromSlash(name))
			raw, err := readRegular(ctx, source, int64(installer.MaxArchiveEntryBytes))
			if errors.Is(err, os.ErrNotExist) {
				if err = os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if err = writeFile(ctx, target, raw, false); err != nil {
				return err
			}
		}
		return nil
	}
	return dir, finish, nil
}

func managedGoTempRoot() (string, error) {
	// Portable installations can place TEMP inside their own long path.
	// The user's local cache provides a short parent for compiler scratch and
	// cache data while leaving the persistent app/artifact storage in place.
	// Inspect the environment before GetTempPath2, which can itself stall on
	// a path exceeding MAX_PATH on supported Windows versions.
	if len(utf16.Encode([]rune(os.Getenv("TMP")))) > 200 || len(utf16.Encode([]rune(os.Getenv("TEMP")))) > 200 {
		return os.UserCacheDir()
	}
	return os.TempDir(), nil
}

// Go cannot spawn compile/link until its suspended primary thread belongs to
// our kill-on-close Job. This is the same admission order as the native host.
func resumeCompilerCommand(process *os.Process) error {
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
				return errors.New("compiler primary thread was not suspended exactly once")
			}
			return nil
		}
		if err = windows.Thread32Next(snapshot, &entry); err != nil {
			return fmt.Errorf("find suspended compiler thread: %w", err)
		}
	}
}

type compilerJobAccounting struct {
	TotalUserTime, TotalKernelTime, PeriodUserTime, PeriodKernelTime          int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses, TerminatedProcesses uint32
}

func guardCompilerCommand(process *os.Process) (stop func() error, closeGuard func(), err error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = windows.CloseHandle(job)
		}
	}()
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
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
			var accounting compilerJobAccounting
			if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil); err != nil {
				return err
			}
			if accounting.ActiveProcesses == 0 {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%d compiler processes did not exit", accounting.ActiveProcesses)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return stop, func() { _ = windows.CloseHandle(job) }, nil
}
