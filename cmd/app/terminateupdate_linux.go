// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build linux

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type updateProcessIdentity struct {
	pid        int
	pidfd      int
	startTicks uint64
	session    int
}

type linuxProcessStat struct {
	pid        int
	ppid       int
	session    int
	state      byte
	startTicks uint64
}

var errUpdateProcessGone = errors.New("update process is gone")

func captureUpdateRootProcess(pid int, expectedImage string, _ time.Time) (updateProcessIdentity, error) {
	return captureLinuxUpdateRootProcess(pid, expectedImage, os.Stat)
}

func captureLinuxUpdateRootProcess(pid int, expectedImage string, statImage func(string) (os.FileInfo, error)) (updateProcessIdentity, error) {
	if pid <= 0 {
		return updateProcessIdentity{}, errors.New("invalid replacement PID")
	}
	before, err := readLinuxProcessStat(pid)
	if err != nil {
		return updateProcessIdentity{}, err
	}
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return updateProcessIdentity{}, fmt.Errorf("pidfd_open replacement: %w", err)
	}
	identity := updateProcessIdentity{pid: pid, pidfd: pidfd, startTicks: before.startTicks, session: before.session}
	keep := false
	defer func() {
		if !keep {
			_ = unix.Close(pidfd)
		}
	}()

	after, err := readLinuxProcessStat(pid)
	if err != nil {
		return updateProcessIdentity{}, err
	}
	if after.startTicks != before.startTicks {
		return updateProcessIdentity{}, errors.New("replacement PID changed while opening pidfd")
	}
	if after.session != pid {
		return updateProcessIdentity{}, fmt.Errorf("replacement PID %d is not its session leader", pid)
	}
	identity.session = after.session
	if expectedImage != "" && after.state != 'Z' {
		actualInfo, actualErr := statImage(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
		expectedInfo, expectedErr := statImage(expectedImage)
		if expectedErr != nil {
			return updateProcessIdentity{}, fmt.Errorf("stat replacement target image: %w", expectedErr)
		}
		if errors.Is(actualErr, os.ErrNotExist) {
			// exit_mm removes /proc/PID/exe before the process becomes a zombie
			// and signals its pidfd. Do not recapture its PID or retry the image:
			// only a proven exit of this pinned generation permits the same
			// terminal-root handling as an initially observed zombie.
			if err := confirmLinuxUpdateRootExit(identity, time.Second); err != nil {
				return updateProcessIdentity{}, fmt.Errorf("stat replacement process image: %w; terminal exit proof: %w", actualErr, err)
			}
		} else if actualErr != nil {
			return updateProcessIdentity{}, fmt.Errorf("stat replacement process image: %w", actualErr)
		} else if !os.SameFile(actualInfo, expectedInfo) {
			firstMismatch := linuxUpdateImageMismatchError(identity, after, expectedImage, actualInfo, expectedInfo)
			parentInfo, parentErr := os.Stat("/proc/self/exe")
			if parentErr != nil || !os.SameFile(actualInfo, parentInfo) {
				return updateProcessIdentity{}, firstMismatch
			}
			// Newer Linux exec ordering can close the exec status pipe before
			// installing the new image (kernel commit e780259b54e6). Cmd.Start
			// can therefore expose the inherited image. Keep this exact
			// pidfd and require the frozen target identity within one deadline;
			// a foreign image, target replacement or uncertain observation fails.
			observedAt := time.Now()
			targetConfirmed, err := waitLinuxUpdateRootImage(identity, expectedImage, expectedInfo, parentInfo, statImage, time.Second)
			if err != nil {
				return updateProcessIdentity{}, fmt.Errorf("%w; replacement image readiness: %w", firstMismatch, err)
			}
			if targetConfirmed {
				log.Printf("[updater] Replacement executable identity confirmed after parent image: pid=%d elapsed_ms=%d", identity.pid, time.Since(observedAt).Milliseconds())
			}
		}
	}
	keep = true
	return identity, nil
}

// waitLinuxUpdateRootImage never recaptures a numeric PID or changes the target
// identity. Only the already observed parent image may be transient; success
// requires the exact frozen executable or terminal proof of the same generation.
func waitLinuxUpdateRootImage(identity updateProcessIdentity, expectedImage string, expectedInfo, parentInfo os.FileInfo, statImage func(string) (os.FileInfo, error), maxWait time.Duration) (bool, error) {
	deadline := time.Now().Add(maxWait)
	procImage := filepath.Join("/proc", strconv.Itoa(identity.pid), "exe")
	checkTarget := func() error {
		current, err := statImage(expectedImage)
		if err != nil {
			return fmt.Errorf("revalidate replacement target image: %w", err)
		}
		if !os.SameFile(current, expectedInfo) {
			return errors.New("replacement target image changed while waiting for exec")
		}
		return nil
	}
	checkGeneration := func() (linuxProcessStat, bool, error) {
		current, err := readLinuxProcessStat(identity.pid)
		if err != nil {
			return current, false, fmt.Errorf("revalidate replacement generation: %w", err)
		}
		if current.startTicks != identity.startTicks || current.session != identity.session || current.session != identity.pid {
			return current, false, errors.New("replacement generation or session changed while waiting for exec")
		}
		alive, err := updateProcessIdentityAlive(identity)
		if err != nil {
			return current, false, fmt.Errorf("poll replacement image readiness: %w", err)
		}
		return current, alive, nil
	}
	confirmExit := func() (bool, error) {
		if err := confirmLinuxUpdateRootExit(identity, time.Until(deadline)); err != nil {
			return false, fmt.Errorf("terminal exit proof while waiting for exec: %w", err)
		}
		return false, checkTarget()
	}
	for {
		if time.Until(deadline) <= 0 {
			return false, errors.New("replacement still has parent image after exec readiness deadline")
		}
		if err := checkTarget(); err != nil {
			return false, err
		}
		before, alive, err := checkGeneration()
		if err != nil {
			return false, err
		}
		if !alive || before.state == 'Z' || before.state == 'X' {
			return confirmExit()
		}
		actualInfo, actualErr := statImage(procImage)
		if err := checkTarget(); err != nil {
			return false, err
		}
		if errors.Is(actualErr, os.ErrNotExist) {
			_, err := confirmExit()
			if err != nil {
				return false, fmt.Errorf("stat replacement process image: %w; %w", actualErr, err)
			}
			return false, nil
		}
		if actualErr != nil {
			return false, fmt.Errorf("stat replacement process image: %w", actualErr)
		}
		isTarget := os.SameFile(actualInfo, expectedInfo)
		if !isTarget && !os.SameFile(actualInfo, parentInfo) {
			return false, errors.New("replacement changed to an unexpected image while waiting for exec")
		}
		after, alive, err := checkGeneration()
		if err != nil {
			return false, err
		}
		if !alive || after.state == 'Z' || after.state == 'X' {
			return confirmExit()
		}
		if isTarget {
			if err := checkTarget(); err != nil {
				return false, err
			}
			if time.Until(deadline) <= 0 {
				return false, errors.New("replacement image readiness deadline expired before proof completed")
			}
			return true, nil
		}
		remaining := time.Until(deadline)
		if remaining > 5*time.Millisecond {
			remaining = 5 * time.Millisecond
		}
		if remaining > 0 {
			time.Sleep(remaining)
		}
	}
}

// linuxUpdateImageMismatchError preserves the first failed identity comparison.
// Later observations inside this error are diagnostic only, never acceptance proof.
// Do not include executable paths, arguments, environment or file contents.
func linuxUpdateImageMismatchError(identity updateProcessIdentity, first linuxProcessStat, expectedImage string, actualInfo, expectedInfo os.FileInfo) error {
	procImage := filepath.Join("/proc", strconv.Itoa(identity.pid), "exe")
	fileID := func(info os.FileInfo) string {
		if info == nil {
			return "unavailable"
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return "unavailable"
		}
		return fmt.Sprintf("dev:%d,ino:%d,mode:%o,size:%d", stat.Dev, stat.Ino, stat.Mode, stat.Size)
	}
	mountID := func(path string) string {
		var stat unix.Statx_t
		if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &stat); err != nil {
			return "unavailable"
		}
		if stat.Mask&unix.STATX_MNT_ID == 0 {
			return "unavailable"
		}
		return fmt.Sprintf("mount:%d,dev:%d:%d,ino:%d", stat.Mnt_id, stat.Dev_major, stat.Dev_minor, stat.Ino)
	}
	fileSystem := func(path string) string {
		var stat unix.Statfs_t
		if err := unix.Statfs(path, &stat); err != nil {
			return "unavailable"
		}
		return fmt.Sprintf("%x", uint64(stat.Type))
	}
	// O_PATH pins the observed image without reading it or changing permissions.
	pinnedID := "unavailable"
	if fd, err := unix.Open(procImage, unix.O_PATH|unix.O_CLOEXEC, 0); err == nil {
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err == nil {
			pinnedID = fmt.Sprintf("dev:%d,ino:%d,mode:%o,size:%d", stat.Dev, stat.Ino, stat.Mode, stat.Size)
		}
		_ = unix.Close(fd)
	}
	parentInfo, parentErr := os.Stat("/proc/self/exe")
	current, currentErr := readLinuxProcessStat(identity.pid)
	alive, aliveErr := updateProcessIdentityAlive(identity)
	link, linkErr := os.Readlink(procImage)
	linkClass := "unavailable"
	if linkErr == nil {
		linkClass = "different"
		if link == expectedImage {
			linkClass = "expected"
		} else if link == expectedImage+" (deleted)" {
			linkClass = "expected-deleted"
		}
	}
	return fmt.Errorf("replacement process image does not match target: first_actual={%s} first_expected={%s} later_pinned_image={%s} later_actual_mount={%s} later_expected_mount={%s} later_actual_fs=%s later_expected_fs=%s actual_is_parent=%t parent_unavailable=%t pid=%d first_session=%d first_start=%d first_state=%c later_session=%d later_start=%d later_state=%d later_stat_unavailable=%t later_pidfd_alive=%t later_pidfd_unavailable=%t later_image_link=%s", fileID(actualInfo), fileID(expectedInfo), pinnedID, mountID(procImage), mountID(expectedImage), fileSystem(procImage), fileSystem(expectedImage), parentErr == nil && os.SameFile(actualInfo, parentInfo), parentErr != nil, identity.pid, first.session, first.startTicks, first.state, current.session, current.startTicks, current.state, currentErr != nil, alive, aliveErr != nil, linkClass)
}

func confirmLinuxUpdateRootExit(identity updateProcessIdentity, maxWait time.Duration) error {
	return confirmLinuxUpdateRootExitWithPoll(identity, maxWait, unix.Poll)
}

func confirmLinuxUpdateRootExitWithPoll(identity updateProcessIdentity, maxWait time.Duration, poll func([]unix.PollFd, int) (int, error)) error {
	deadline := time.Now().Add(maxWait)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errors.New("replacement exit proof timed out")
		}
		// Round up without granting a new wait budget after interrupted polls.
		timeout := int((remaining + time.Millisecond - 1) / time.Millisecond)
		fds := []unix.PollFd{{Fd: int32(identity.pidfd), Events: unix.POLLIN}}
		n, err := poll(fds, timeout)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("poll replacement exit: %w", err)
		}
		alive, err := linuxPidfdPollAlive(n, fds[0].Revents)
		if err != nil {
			return err
		}
		if alive {
			return errors.New("replacement exit proof timed out")
		}
		terminal, err := readLinuxProcessStat(identity.pid)
		if err != nil {
			return fmt.Errorf("revalidate exited replacement: %w", err)
		}
		if terminal.startTicks != identity.startTicks || terminal.session != identity.session || terminal.session != identity.pid {
			return errors.New("replacement generation or session changed before exit proof")
		}
		if terminal.state != 'Z' && terminal.state != 'X' {
			return fmt.Errorf("replacement pidfd reported exit without terminal process state: %c", terminal.state)
		}
		return nil
	}
}

func captureUpdateProcessTree(root updateProcessIdentity) ([]updateProcessIdentity, error) {
	table, err := readLinuxProcessTable()
	if err != nil {
		return nil, err
	}
	matchesRoot, err := linuxProcessTableMatchesRoot(root, table)
	if err != nil {
		return nil, fmt.Errorf("validate replacement session generation: %w", err)
	}
	if !matchesRoot {
		// The numeric session-leader PID now belongs to another generation.
		// Never reinterpret that new session as the replacement's tree.
		return nil, nil
	}
	descendants := linuxDescendants(root.pid, table)
	pids := make([]int, 0)
	for pid, stat := range table {
		if pid == os.Getpid() || stat.state == 'Z' {
			continue
		}
		if stat.session == root.session || descendants[pid] {
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)

	identities := make([]updateProcessIdentity, 0, len(pids))
	var firstErr error
	for _, pid := range pids {
		stat := table[pid]
		identity, captureErr := captureLinuxUpdateProcess(stat)
		if errors.Is(captureErr, errUpdateProcessGone) {
			continue
		}
		if captureErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("capture PID %d: %w", pid, captureErr)
			}
			continue
		}
		if stat.session != root.session && !linuxAncestryStillMatches(pid, root, table) {
			alive, aliveErr := updateProcessIdentityAlive(identity)
			closeUpdateProcessIdentity(identity)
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
		current, statErr := readLinuxProcessStat(pid)
		if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ESRCH) {
			closeUpdateProcessIdentity(identity)
			continue
		}
		if statErr != nil {
			closeUpdateProcessIdentity(identity)
			if firstErr == nil {
				firstErr = fmt.Errorf("revalidate PID %d: %w", pid, statErr)
			}
			continue
		}
		if current.startTicks != identity.startTicks {
			closeUpdateProcessIdentity(identity)
			continue
		}
		identity.session = current.session
		identities = append(identities, identity)
	}
	return identities, firstErr
}

func linuxProcessTableMatchesRoot(root updateProcessIdentity, table map[int]linuxProcessStat) (bool, error) {
	current, exists := table[root.pid]
	if !exists {
		// An exited session leader disappears while its original session can
		// still contain children, so absence alone is not a generation change.
		return true, nil
	}
	if current.startTicks != root.startTicks || current.session != root.session {
		return false, nil
	}
	if current.state == 'Z' {
		return true, nil
	}
	// starttime is tick-granular. The stable pidfd closes the remaining tiny
	// collision: a live /proc entry cannot be the old process if its pidfd has
	// already reported exit.
	alive, err := updateProcessIdentityAlive(root)
	if err != nil {
		return false, err
	}
	return alive, nil
}

func captureLinuxUpdateProcess(stat linuxProcessStat) (updateProcessIdentity, error) {
	pidfd, err := unix.PidfdOpen(stat.pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return updateProcessIdentity{}, errUpdateProcessGone
	}
	if err != nil {
		return updateProcessIdentity{}, err
	}
	current, err := readLinuxProcessStat(stat.pid)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		_ = unix.Close(pidfd)
		return updateProcessIdentity{}, errUpdateProcessGone
	}
	if err != nil {
		_ = unix.Close(pidfd)
		return updateProcessIdentity{}, err
	}
	if current.startTicks != stat.startTicks {
		_ = unix.Close(pidfd)
		return updateProcessIdentity{}, errUpdateProcessGone
	}
	return updateProcessIdentity{
		pid:        stat.pid,
		pidfd:      pidfd,
		startTicks: stat.startTicks,
		session:    current.session,
	}, nil
}

func updateProcessIdentityPID(identity updateProcessIdentity) int { return identity.pid }

func updateProcessIdentityKey(identity updateProcessIdentity) updateProcessKey {
	return updateProcessKey{pid: identity.pid, startA: int64(identity.startTicks)}
}

func updateProcessIdentityAlive(identity updateProcessIdentity) (bool, error) {
	return updateProcessIdentityAliveWithPoll(identity, unix.Poll)
}

func updateProcessIdentityAliveWithPoll(identity updateProcessIdentity, poll func([]unix.PollFd, int) (int, error)) (bool, error) {
	// A signal storm must not keep this inner check past the termination
	// phase's deadline indefinitely. Exhausted retries remain fail-closed.
	const maxPollAttempts = 8
	for attempt := 1; ; attempt++ {
		fds := []unix.PollFd{{Fd: int32(identity.pidfd), Events: unix.POLLIN}}
		n, err := poll(fds, 0)
		if errors.Is(err, unix.EINTR) && attempt < maxPollAttempts {
			// A signal can interrupt even a non-blocking poll. Retry the same
			// stable pidfd without interpreting interrupted result fields.
			continue
		}
		if err != nil {
			return false, err
		}
		return linuxPidfdPollAlive(n, fds[0].Revents)
	}
}

func linuxPidfdPollAlive(n int, revents int16) (bool, error) {
	if n == 0 && revents == 0 {
		return true, nil
	}
	if revents&unix.POLLNVAL != 0 {
		return false, unix.EBADF
	}
	if revents&unix.POLLERR != 0 {
		return false, fmt.Errorf("pidfd poll error event %#x", revents)
	}
	// pidfds become readable when their process exits. A reaped process can
	// additionally report POLLHUP, so HUP is safe only alongside POLLIN.
	if revents&unix.POLLIN != 0 {
		unexpected := revents &^ (unix.POLLIN | unix.POLLHUP)
		if unexpected != 0 {
			return false, fmt.Errorf("unexpected pidfd poll events %#x", revents)
		}
		return false, nil
	}
	return false, fmt.Errorf("pidfd poll returned %d with non-exit events %#x", n, revents)
}

func signalUpdateProcessIdentity(identity updateProcessIdentity, signal syscall.Signal) error {
	err := unix.PidfdSendSignal(identity.pidfd, unix.Signal(signal), nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}

func closeUpdateProcessIdentity(identity updateProcessIdentity) {
	if identity.pidfd >= 0 {
		_ = unix.Close(identity.pidfd)
	}
}

func readLinuxProcessTable() (map[int]linuxProcessStat, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	table := make(map[int]linuxProcessStat)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		stat, err := readLinuxProcessStat(pid)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read /proc/%d/stat: %w", pid, err)
		}
		table[pid] = stat
	}
	return table, nil
}

func readLinuxProcessStat(pid int) (linuxProcessStat, error) {
	path := filepath.Join("/proc", strconv.Itoa(pid), "stat")
	data, err := os.ReadFile(path)
	if err != nil {
		return linuxProcessStat{}, err
	}
	line := strings.TrimSpace(string(data))
	open := strings.IndexByte(line, '(')
	close := strings.LastIndex(line, ") ")
	if open <= 0 || close <= open {
		return linuxProcessStat{}, errors.New("malformed proc stat command")
	}
	parsedPID, err := strconv.Atoi(strings.TrimSpace(line[:open]))
	if err != nil || parsedPID != pid {
		return linuxProcessStat{}, errors.New("proc stat PID mismatch")
	}
	fields := strings.Fields(line[close+2:])
	// fields[0] is field 3 (state); starttime is field 22.
	if len(fields) <= 19 || len(fields[0]) != 1 {
		return linuxProcessStat{}, errors.New("short proc stat record")
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return linuxProcessStat{}, fmt.Errorf("parse proc stat PPID: %w", err)
	}
	session, err := strconv.Atoi(fields[3])
	if err != nil {
		return linuxProcessStat{}, fmt.Errorf("parse proc stat session: %w", err)
	}
	startTicks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return linuxProcessStat{}, fmt.Errorf("parse proc stat start time: %w", err)
	}
	return linuxProcessStat{
		pid: pid, ppid: ppid, session: session,
		state: fields[0][0], startTicks: startTicks,
	}, nil
}

func linuxDescendants(root int, table map[int]linuxProcessStat) map[int]bool {
	descendants := map[int]bool{root: true}
	for changed := true; changed; {
		changed = false
		for pid, stat := range table {
			if descendants[stat.ppid] && !descendants[pid] {
				descendants[pid] = true
				changed = true
			}
		}
	}
	return descendants
}

func linuxAncestryStillMatches(pid int, root updateProcessIdentity, table map[int]linuxProcessStat) bool {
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
		current, err := readLinuxProcessStat(pid)
		if err != nil || current.startTicks != snapshot.startTicks || current.ppid != snapshot.ppid {
			return false
		}
		pid = snapshot.ppid
	}
	current, err := readLinuxProcessStat(root.pid)
	return err == nil && current.startTicks == root.startTicks
}
