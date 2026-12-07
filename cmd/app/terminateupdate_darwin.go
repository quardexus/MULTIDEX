// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build darwin

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const darwinZombieState = 5

type updateProcessIdentity struct {
	pid       int
	startSec  int64
	startUsec int32
	session   int
}

type darwinProcessRecord struct {
	identity updateProcessIdentity
	ppid     int
	state    int8
}

var (
	readDarwinUpdateProcess      = readDarwinProcess
	readDarwinUpdateProcessImage = readDarwinProcessImage
	readDarwinKinfoProcessSlice  = unix.SysctlKinfoProcSlice
	killDarwinUpdateProcess      = unix.Kill
)

func captureUpdateRootProcess(pid int, expectedImage string, notBefore time.Time) (updateProcessIdentity, error) {
	record, err := readDarwinUpdateProcess(pid)
	if err != nil {
		return updateProcessIdentity{}, err
	}
	startedAt := time.Unix(record.identity.startSec, int64(record.identity.startUsec)*int64(time.Microsecond))
	// P_starttime has microsecond precision. Permit only its sub-microsecond
	// truncation relative to the user-space timestamp captured before Start.
	if !notBefore.IsZero() && startedAt.Before(notBefore.Add(-time.Microsecond)) {
		return updateProcessIdentity{}, fmt.Errorf("replacement PID %d predates its launch", pid)
	}
	if record.identity.session != pid {
		return updateProcessIdentity{}, fmt.Errorf("replacement PID %d is not its session leader", pid)
	}
	if expectedImage != "" && record.state != darwinZombieState {
		actualImage, imageErr := readDarwinUpdateProcessImage(pid)
		if imageErr != nil {
			return updateProcessIdentity{}, fmt.Errorf("read replacement process image: %w", imageErr)
		}
		actualInfo, actualErr := os.Stat(actualImage)
		expectedInfo, expectedErr := os.Stat(expectedImage)
		if actualErr != nil || expectedErr != nil || !os.SameFile(actualInfo, expectedInfo) {
			return updateProcessIdentity{}, errors.New("replacement process image does not match target")
		}
	}
	return record.identity, nil
}

func readDarwinProcessImage(pid int) (string, error) {
	data, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", err
	}
	// KERN_PROCARGS2 starts with a native int argc (32 bits on supported
	// Darwin architectures), followed by the NUL-terminated executable path.
	const argcSize = 4
	if len(data) <= argcSize {
		return "", errors.New("short kern.procargs2 record")
	}
	pathData := data[argcSize:]
	end := bytes.IndexByte(pathData, 0)
	if end <= 0 {
		return "", errors.New("kern.procargs2 record has no executable path")
	}
	return string(pathData[:end]), nil
}

func captureUpdateProcessTree(root updateProcessIdentity) ([]updateProcessIdentity, error) {
	kprocs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	table := make(map[int]darwinProcessRecord, len(kprocs))
	var firstErr error
	for i := range kprocs {
		kp := &kprocs[i]
		pid := int(kp.Proc.P_pid)
		if pid <= 0 || pid == os.Getpid() {
			continue
		}
		sid, sidErr := unix.Getsid(pid)
		if errors.Is(sidErr, unix.ESRCH) || errors.Is(sidErr, unix.ENOENT) {
			continue
		}
		if sidErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("read PID %d session: %w", pid, sidErr)
			}
			continue
		}
		started := kp.Proc.P_starttime
		table[pid] = darwinProcessRecord{
			identity: updateProcessIdentity{
				pid: pid, startSec: started.Sec, startUsec: started.Usec, session: sid,
			},
			ppid:  int(kp.Eproc.Ppid),
			state: kp.Proc.P_stat,
		}
	}
	if !darwinProcessTableMatchesRoot(root, table) {
		// A recycled numeric leader creates a different session generation.
		// Do not classify that unrelated session by the old numeric SID.
		return nil, firstErr
	}
	descendants := darwinDescendants(root.pid, table)
	pids := make([]int, 0)
	for pid, record := range table {
		if record.state == darwinZombieState {
			continue
		}
		if record.identity.session == root.session || descendants[pid] {
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)

	identities := make([]updateProcessIdentity, 0, len(pids))
	for _, pid := range pids {
		snapshot := table[pid]
		current, currentErr := readDarwinUpdateProcess(pid)
		if processIdentityIsGone(currentErr) {
			continue
		}
		if currentErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("revalidate PID %d: %w", pid, currentErr)
			}
			continue
		}
		if current.state == darwinZombieState || !sameDarwinProcessIdentity(current.identity, snapshot.identity) {
			continue
		}
		if snapshot.identity.session != root.session && !darwinAncestryStillMatches(pid, root, table) {
			alive, aliveErr := updateProcessIdentityAlive(current.identity)
			if firstErr == nil {
				switch {
				case aliveErr != nil:
					firstErr = fmt.Errorf("revalidate PID %d ancestry: %w", pid, aliveErr)
				case alive:
					firstErr = fmt.Errorf("PID %d ancestry changed while capturing replacement tree", pid)
				}
			}
			continue
		}
		identities = append(identities, current.identity)
	}
	return identities, firstErr
}

func darwinProcessTableMatchesRoot(root updateProcessIdentity, table map[int]darwinProcessRecord) bool {
	current, exists := table[root.pid]
	return !exists || (sameDarwinProcessIdentity(current.identity, root) && current.identity.session == root.session)
}

func readDarwinProcess(pid int) (darwinProcessRecord, error) {
	if pid <= 0 {
		return darwinProcessRecord{}, unix.EINVAL
	}
	first, err := readDarwinKinfoProcess(pid)
	if err != nil {
		return darwinProcessRecord{}, err
	}
	sid, err := unix.Getsid(pid)
	if err != nil {
		return darwinProcessRecord{}, err
	}
	// Re-read after Getsid. A different start tuple means the numeric PID was
	// recycled between the two syscalls and must never be signalled.
	second, err := readDarwinKinfoProcess(pid)
	if err != nil {
		return darwinProcessRecord{}, err
	}
	if first.Proc.P_starttime.Sec != second.Proc.P_starttime.Sec ||
		first.Proc.P_starttime.Usec != second.Proc.P_starttime.Usec {
		return darwinProcessRecord{}, unix.ESRCH
	}
	started := second.Proc.P_starttime
	return darwinProcessRecord{
		identity: updateProcessIdentity{
			pid: pid, startSec: started.Sec, startUsec: started.Usec, session: sid,
		},
		ppid:  int(second.Eproc.Ppid),
		state: second.Proc.P_stat,
	}, nil
}

func readDarwinKinfoProcess(pid int) (*unix.KinfoProc, error) {
	processes, err := readDarwinKinfoProcessSlice("kern.proc.pid", pid)
	if err != nil {
		return nil, err
	}
	if len(processes) == 0 {
		return nil, unix.ESRCH
	}
	if len(processes) != 1 || int(processes[0].Proc.P_pid) != pid {
		return nil, unix.EIO
	}
	return &processes[0], nil
}

func updateProcessIdentityPID(identity updateProcessIdentity) int { return identity.pid }

func updateProcessIdentityKey(identity updateProcessIdentity) updateProcessKey {
	return updateProcessKey{pid: identity.pid, startA: identity.startSec, startB: int64(identity.startUsec)}
}

func updateProcessIdentityAlive(identity updateProcessIdentity) (bool, error) {
	current, err := readDarwinUpdateProcess(identity.pid)
	if processIdentityIsGone(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current.state == darwinZombieState || !sameDarwinProcessIdentity(current.identity, identity) {
		return false, nil
	}
	return true, nil
}

func signalUpdateProcessIdentity(identity updateProcessIdentity, signal syscall.Signal) error {
	current, err := readDarwinUpdateProcess(identity.pid)
	if processIdentityIsGone(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.state == darwinZombieState || !sameDarwinProcessIdentity(current.identity, identity) {
		return nil
	}
	if err := killDarwinUpdateProcess(identity.pid, unix.Signal(signal)); processIdentityIsGone(err) {
		return nil
	} else {
		return err
	}
}

func closeUpdateProcessIdentity(updateProcessIdentity) {}

func sameDarwinProcessIdentity(a, b updateProcessIdentity) bool {
	return a.pid == b.pid && a.startSec == b.startSec && a.startUsec == b.startUsec
}

func processIdentityIsGone(err error) bool {
	return errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOENT)
}

func darwinDescendants(root int, table map[int]darwinProcessRecord) map[int]bool {
	descendants := map[int]bool{root: true}
	for changed := true; changed; {
		changed = false
		for pid, record := range table {
			if descendants[record.ppid] && !descendants[pid] {
				descendants[pid] = true
				changed = true
			}
		}
	}
	return descendants
}

func darwinAncestryStillMatches(pid int, root updateProcessIdentity, table map[int]darwinProcessRecord) bool {
	seen := make(map[int]struct{})
	for pid != root.pid {
		if pid <= 0 {
			return false
		}
		if _, exists := seen[pid]; exists {
			return false
		}
		seen[pid] = struct{}{}
		snapshot, ok := table[pid]
		if !ok {
			return false
		}
		current, err := readDarwinUpdateProcess(pid)
		if err != nil || !sameDarwinProcessIdentity(current.identity, snapshot.identity) || current.ppid != snapshot.ppid {
			return false
		}
		pid = snapshot.ppid
	}
	current, err := readDarwinUpdateProcess(root.pid)
	return err == nil && sameDarwinProcessIdentity(current.identity, root)
}
