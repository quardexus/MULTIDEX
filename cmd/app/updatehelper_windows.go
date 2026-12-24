// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/quardexus/multidex/internal/portableruntime"
	"github.com/quardexus/multidex/internal/selfupdate"
	"golang.org/x/sys/windows"
)

const (
	windowsUpdateHelperFlag     = "--quardexus-update-helper"
	windowsUpdateHelperProtocol = "quardexus.windows-update-helper.v1"
	windowsUpdateHelperCleanup  = "QUARDEXUS_UPDATE_HELPER_CLEANUP"
	maxWindowsUpdatePlanSize    = 1 << 20
	windowsUpdateParentGrace    = 15 * time.Second
	windowsUpdateMaxParentGrace = 2 * time.Minute
)

var (
	windowsUpdateVersionRE       = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	windowsUpdateSHA256RE        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	windowsUpdateHelperProcAttr  = updaterHelperSysProcAttr
	windowsUpdateTargetProcAttr  = updaterRelaunchSysProcAttr
	windowsRollbackFiles         = selfupdate.RollbackFiles
	windowsUpdateReadyWait       = 30 * time.Second
	windowsUpdateRestartGateWait = 10 * time.Second
	windowsUpdateLockWait        = 60 * time.Second
)

// windowsUpdatePlan is deliberately self-contained. The GUI hashes the exact
// JSON bytes and passes that digest out-of-band on the helper command line;
// the helper reads the file once, verifies that digest, rejects unknown JSON
// fields and then deletes the plan before touching the installation.
type windowsUpdatePlan struct {
	Protocol          string                   `json:"protocol"`
	Target            string                   `json:"target"`
	Staged            string                   `json:"staged"`
	Backup            string                   `json:"backup"`
	Helper            string                   `json:"helper"`
	OldPID            int                      `json:"old_pid"`
	OldCreated        int64                    `json:"old_created"`
	OldChildren       []windowsProcessIdentity `json:"old_children"`
	Version           string                   `json:"version"`
	StagedSize        int64                    `json:"staged_size"`
	StagedSHA256      string                   `json:"staged_sha256"`
	OldSize           int64                    `json:"old_size"`
	OldSHA256         string                   `json:"old_sha256"`
	HelperSize        int64                    `json:"helper_size"`
	HelperSHA256      string                   `json:"helper_sha256"`
	Args              []string                 `json:"args"`
	WorkDir           string                   `json:"work_dir"`
	HTTPPort          int                      `json:"http_port,omitempty"`
	ParentGraceMillis int64                    `json:"parent_grace_ms,omitempty"`
}

type windowsProcessIdentity struct {
	PID     int   `json:"pid"`
	Created int64 `json:"created"`
}

// runUpdateHelperIfRequested runs before any normal application
// initialization. A copied helper therefore never opens a WebView, binds a
// port, migrates configuration, or starts modules.
func runUpdateHelperIfRequested() (bool, int) {
	if len(os.Args) < 2 || os.Args[1] != windowsUpdateHelperFlag {
		return false, 0
	}
	if len(os.Args) != 4 {
		return true, 2
	}
	currentExe, err := os.Executable()
	if err != nil {
		return true, 2
	}
	plan, err := readWindowsUpdatePlanForHelper(os.Args[2], os.Args[3], currentExe)
	if err != nil {
		return true, 2
	}
	updateLog, err := openWindowsUpdateLog(plan.Target)
	if err != nil {
		return true, 2
	}
	log.SetOutput(updateLog)
	defer updateLog.Close()
	log.SetPrefix("[update-helper] ")
	if err := consumeWindowsUpdatePlan(os.Args[2], os.Args[3], plan.Target); err != nil {
		log.Printf("Update v%s cannot consume its one-shot plan: %v", plan.Version, err)
		return true, 2
	}
	restartGate, err := acquireHostRestartGate(filepath.Dir(plan.Target), windowsUpdateRestartGateWait)
	if err != nil {
		log.Printf("Update v%s cannot acquire restart gate: %v", plan.Version, err)
		return true, 2
	}
	defer restartGate.Close()
	// READY is the hand-off commit point. The helper owns the restart gate
	// before the old process gives up pending-update ownership, so no ordinary
	// launcher can enter between the old lifetime lock and the replacement.
	if err := writeWindowsUpdateHelperReady(os.Stdout, os.Args[3]); err != nil {
		log.Printf("Update v%s cannot acknowledge restart gate ownership: %v", plan.Version, err)
		return true, 2
	}

	if err := executeWindowsUpdatePlan(plan, plan.parentGrace(), 120*time.Second, 2*time.Second); err != nil {
		log.Printf("Update v%s failed: %v", plan.Version, err)
		return true, 1
	}
	log.Printf("Update v%s applied", plan.Version)
	return true, 0
}

func openWindowsUpdateLog(target string) (*os.File, error) {
	layout, err := portableruntime.Resolve(filepath.Dir(target))
	if err != nil {
		return nil, err
	}
	// The helper runs before ordinary application initialization. Prepare the
	// hierarchy from multistor down so a preplanted junction at multistor or
	// runtime cannot redirect update or log writes outside the installation.
	if err := portableruntime.Prepare(layout); err != nil {
		return nil, fmt.Errorf("prepare portable update hierarchy: %w", err)
	}
	if _, err := selfupdate.PrepareArtifactDirectory(target); err != nil {
		return nil, fmt.Errorf("protect update transaction directory: %w", err)
	}
	defer func() { _ = selfupdate.RemoveArtifactDirectoryIfEmpty(target) }()
	if err := portableruntime.HardenSecurityDirectory(layout.Logs); err != nil {
		return nil, fmt.Errorf("protect update log directory: %w", err)
	}
	path := filepath.Join(layout.Logs, "multidex-app.log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := portableruntime.HardenSecurityDirectory(layout.Logs); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("protect update log file: %w", err)
	}
	return file, nil
}

// handoffPendingUpdate copies the currently running, trusted application to a
// distinct helper image. Windows may lock a running executable, so the helper
// waits on the exact old PID and on the per-install SMB-aware lock before it
// swaps any file.
func handoffPendingUpdate(p *pendingUpdate) (bool, error) {
	if p == nil {
		return true, errors.New("missing pending update")
	}
	target, err := filepath.Abs(p.target)
	if err != nil {
		return true, fmt.Errorf("resolve update target: %w", err)
	}
	staged, err := filepath.Abs(p.staged)
	if err != nil {
		return true, fmt.Errorf("resolve staged update: %w", err)
	}
	currentExe, err := os.Executable()
	if err != nil {
		return true, fmt.Errorf("resolve current executable: %w", err)
	}
	currentExe, err = filepath.Abs(currentExe)
	if err != nil {
		return true, fmt.Errorf("resolve current executable: %w", err)
	}
	currentInfo, err := os.Stat(currentExe)
	if err != nil {
		return true, fmt.Errorf("inspect current executable: %w", err)
	}
	targetInfo, err := os.Stat(target)
	if err != nil {
		return true, fmt.Errorf("inspect update target: %w", err)
	}
	if !os.SameFile(currentInfo, targetInfo) {
		return true, errors.New("update target is not the running executable")
	}
	if err := validateWindowsUpdateFileName(target, staged, "update"); err != nil {
		return true, err
	}
	if !windowsUpdateVersionRE.MatchString(p.version) || !windowsUpdateSHA256RE.MatchString(p.sha256) || p.size <= 0 {
		return true, errors.New("pending update identity is invalid")
	}
	if err := verifyWindowsUpdateFile(staged, p.size, p.sha256); err != nil {
		return true, fmt.Errorf("reverify staged update: %w", err)
	}

	oldSize, oldSHA, err := hashWindowsUpdateFile(target)
	if err != nil {
		return true, fmt.Errorf("hash current executable: %w", err)
	}
	helper, helperSize, helperSHA, err := copyWindowsUpdateHelper(currentExe, target)
	if err != nil {
		return true, err
	}
	keepHelper := false
	defer func() {
		if !keepHelper {
			_ = os.Remove(helper)
			_ = selfupdate.RemoveArtifactDirectoryIfEmpty(target)
		}
	}()

	workDir := resolveUpdateRestartDirectory(p.workDir, target)

	oldCreated, err := windowsProcessCreationTime(windows.CurrentProcess())
	if err != nil {
		return true, fmt.Errorf("identify current process: %w", err)
	}
	backup, err := selfupdate.BackupPath(target)
	if err != nil {
		return true, fmt.Errorf("resolve update backup: %w", err)
	}
	plan := windowsUpdatePlan{
		Protocol: windowsUpdateHelperProtocol,
		Target:   target, Staged: staged, Backup: backup, Helper: helper,
		OldPID: os.Getpid(), OldCreated: oldCreated,
		OldChildren: snapshotWindowsDescendantIdentities(os.Getpid(), 0), Version: p.version,
		StagedSize: p.size, StagedSHA256: p.sha256,
		OldSize: oldSize, OldSHA256: oldSHA,
		HelperSize: helperSize, HelperSHA256: helperSHA,
		Args: append([]string(nil), p.args...), WorkDir: workDir, HTTPPort: p.httpPort,
		ParentGraceMillis: windowsUpdateRuntimeGrace(p.shutdownTimeout).Milliseconds(),
	}
	planPath, planHash, err := writeWindowsUpdatePlan(plan)
	if err != nil {
		return true, err
	}
	keepPlan := false
	defer func() {
		if !keepPlan {
			_ = os.Remove(planPath)
			_ = selfupdate.RemoveArtifactDirectoryIfEmpty(target)
		}
	}()

	cmd := exec.Command(helper, windowsUpdateHelperFlag, planPath, planHash)
	cmd.Dir = filepath.Dir(target)
	cmd.Env = cleanWindowsUpdateEnvironment(os.Environ(), "", "")
	cmd.SysProcAttr = windowsUpdateHelperProcAttr()
	readyPipe, err := cmd.StdoutPipe()
	if err != nil {
		return true, fmt.Errorf("create update helper ready pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return true, fmt.Errorf("start update helper: %w", err)
	}
	if err := waitForWindowsUpdateHelperReady(cmd, readyPipe, planHash, windowsUpdateReadyWait); err != nil {
		return true, err
	}
	_ = cmd.Process.Release()
	keepHelper = true
	keepPlan = true
	return true, nil
}

func windowsUpdateHelperReadyMessage(planDigest string) string {
	return windowsUpdateHelperProtocol + " ready " + planDigest
}

func writeWindowsUpdateHelperReady(writer io.Writer, planDigest string) error {
	if !windowsUpdateSHA256RE.MatchString(planDigest) {
		return errors.New("invalid update helper ready digest")
	}
	_, err := fmt.Fprintln(writer, windowsUpdateHelperReadyMessage(planDigest))
	return err
}

func waitForWindowsUpdateHelperReady(cmd *exec.Cmd, pipe io.ReadCloser, planDigest string, timeout time.Duration) error {
	expected := windowsUpdateHelperReadyMessage(planDigest)
	result := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(io.LimitReader(pipe, 1024))
		line, err := reader.ReadString('\n')
		if err != nil {
			result <- fmt.Errorf("read update helper ready acknowledgement: %w", err)
			return
		}
		if strings.TrimSpace(line) != expected {
			result <- errors.New("invalid update helper ready acknowledgement")
			return
		}
		result <- nil
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-result:
		if err == nil {
			_ = pipe.Close()
			return nil
		}
		_ = pipe.Close()
		killAndWaitWindowsUpdateHelper(cmd)
		return err
	case <-timer.C:
		_ = pipe.Close()
		killAndWaitWindowsUpdateHelper(cmd)
		return errors.New("update helper ready acknowledgement timed out")
	}
}

func killAndWaitWindowsUpdateHelper(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

func copyWindowsUpdateHelper(source, target string) (path string, size int64, digest string, err error) {
	dir, err := selfupdate.PrepareArtifactDirectory(target)
	if err != nil {
		return "", 0, "", err
	}
	defer func() { _ = selfupdate.RemoveArtifactDirectoryIfEmpty(target) }()
	base := filepath.Base(target)
	f, err := os.CreateTemp(dir, "."+base+".update-helper-*.exe")
	if err != nil {
		return "", 0, "", fmt.Errorf("create update helper: %w", err)
	}
	path = f.Name()
	helperPath := path
	if err := selfupdate.ValidateArtifactPath(target, path, selfupdate.ArtifactUpdateHelper); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", 0, "", err
	}
	keep := false
	closed := false
	defer func() {
		if !closed {
			if closeErr := f.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
		}
		if !keep {
			_ = os.Remove(helperPath)
		}
	}()

	src, err := os.Open(source)
	if err != nil {
		return "", 0, "", fmt.Errorf("open current executable for helper: %w", err)
	}
	defer src.Close()
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(f, h), src)
	if err != nil {
		return "", 0, "", fmt.Errorf("copy update helper: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", 0, "", fmt.Errorf("sync update helper: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", 0, "", fmt.Errorf("close update helper: %w", err)
	}
	closed = true
	digest = hex.EncodeToString(h.Sum(nil))
	if err := verifyWindowsUpdateFile(path, size, digest); err != nil {
		return "", 0, "", fmt.Errorf("verify copied update helper: %w", err)
	}
	keep = true
	return path, size, digest, nil
}

func writeWindowsUpdatePlan(plan windowsUpdatePlan) (path, digest string, err error) {
	if err := validateWindowsUpdatePlan(plan, plan.Helper); err != nil {
		return "", "", err
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return "", "", fmt.Errorf("encode update helper plan: %w", err)
	}
	if len(data) > maxWindowsUpdatePlanSize {
		return "", "", errors.New("update helper plan is too large")
	}
	dir, err := selfupdate.PrepareArtifactDirectory(plan.Target)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = selfupdate.RemoveArtifactDirectoryIfEmpty(plan.Target) }()
	f, err := os.CreateTemp(dir, "."+filepath.Base(plan.Target)+".update-plan-*.json")
	if err != nil {
		return "", "", fmt.Errorf("create update helper plan: %w", err)
	}
	path = f.Name()
	planPath := path
	if err := selfupdate.ValidateArtifactPath(plan.Target, path, selfupdate.ArtifactUpdatePlan); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", "", err
	}
	keep := false
	closed := false
	defer func() {
		if !closed {
			if closeErr := f.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
		}
		if !keep {
			_ = os.Remove(planPath)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return "", "", fmt.Errorf("write update helper plan: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", "", fmt.Errorf("sync update helper plan: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", "", fmt.Errorf("close update helper plan: %w", err)
	}
	closed = true
	sum := sha256.Sum256(data)
	keep = true
	return path, hex.EncodeToString(sum[:]), nil
}

func readWindowsUpdatePlanForHelper(path, expectedDigest, currentExe string) (windowsUpdatePlan, error) {
	var plan windowsUpdatePlan
	if !windowsUpdateSHA256RE.MatchString(expectedDigest) {
		return plan, errors.New("invalid update helper plan digest")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return plan, fmt.Errorf("inspect update helper plan: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxWindowsUpdatePlanSize {
		return plan, errors.New("invalid update helper plan file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return plan, fmt.Errorf("read update helper plan: %w", err)
	}
	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), expectedDigest) {
		return plan, errors.New("update helper plan digest mismatch")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&plan); err != nil {
		return plan, fmt.Errorf("decode update helper plan: %w", err)
	}
	var trailing interface{}
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return plan, errors.New("update helper plan has trailing data")
	}
	if err := validateWindowsUpdatePlan(plan, currentExe); err != nil {
		return plan, err
	}
	if err := validateWindowsUpdateFileName(plan.Target, path, "update-plan"); err != nil {
		return plan, err
	}
	if plan.OldPID == os.Getpid() {
		return plan, errors.New("update helper cannot wait on itself")
	}
	if err := verifyWindowsUpdateFile(currentExe, plan.HelperSize, plan.HelperSHA256); err != nil {
		return plan, fmt.Errorf("verify running update helper: %w", err)
	}
	return plan, nil
}

// consumeWindowsUpdatePlan deletes the exact digest-verified plan through the
// same Windows handle used to re-read it. It performs the full portable-layout
// preparation first: the initial parse is read-only, so no attacker-controlled
// multistor/runtime junction can redirect a delete outside the installation.
func consumeWindowsUpdatePlan(path, expectedDigest, target string) error {
	if !windowsUpdateSHA256RE.MatchString(expectedDigest) {
		return errors.New("invalid update helper plan digest")
	}
	layout, err := portableruntime.Resolve(filepath.Dir(target))
	if err != nil {
		return err
	}
	if err := portableruntime.Prepare(layout); err != nil {
		return fmt.Errorf("prepare portable update hierarchy: %w", err)
	}
	if _, err := selfupdate.PrepareArtifactDirectory(target); err != nil {
		return fmt.Errorf("protect update transaction directory: %w", err)
	}
	defer func() { _ = selfupdate.RemoveArtifactDirectoryIfEmpty(target) }()
	if err := selfupdate.ValidateArtifactPath(target, filepath.Clean(path), selfupdate.ArtifactUpdatePlan); err != nil {
		return err
	}

	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		handle, openErr := windows.CreateFile(
			name,
			windows.GENERIC_READ|windows.DELETE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
			0,
		)
		if openErr != nil {
			if time.Now().Before(deadline) && (errors.Is(openErr, windows.ERROR_SHARING_VIOLATION) || errors.Is(openErr, windows.ERROR_LOCK_VIOLATION)) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return fmt.Errorf("open one-shot update plan: %w", openErr)
		}
		file := os.NewFile(uintptr(handle), path)
		if file == nil {
			_ = windows.CloseHandle(handle)
			return errors.New("wrap one-shot update plan handle")
		}
		info, statErr := file.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxWindowsUpdatePlanSize {
			_ = file.Close()
			if statErr != nil {
				return fmt.Errorf("inspect one-shot update plan: %w", statErr)
			}
			return errors.New("invalid one-shot update plan file")
		}
		var handleInfo windows.ByHandleFileInformation
		if infoErr := windows.GetFileInformationByHandle(handle, &handleInfo); infoErr != nil {
			_ = file.Close()
			return fmt.Errorf("inspect one-shot update plan attributes: %w", infoErr)
		}
		if handleInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			_ = file.Close()
			return errors.New("one-shot update plan is a reparse point")
		}
		data, readErr := io.ReadAll(io.LimitReader(file, maxWindowsUpdatePlanSize+1))
		if readErr != nil || int64(len(data)) != info.Size() {
			_ = file.Close()
			if readErr != nil {
				return fmt.Errorf("reread one-shot update plan: %w", readErr)
			}
			return errors.New("one-shot update plan changed while being read")
		}
		digest := sha256.Sum256(data)
		if !strings.EqualFold(hex.EncodeToString(digest[:]), expectedDigest) {
			_ = file.Close()
			return errors.New("one-shot update plan digest mismatch")
		}
		deleteFile := uint32(1)
		deleteErr := windows.SetFileInformationByHandle(
			handle,
			windows.FileDispositionInfo,
			(*byte)(unsafe.Pointer(&deleteFile)),
			uint32(unsafe.Sizeof(deleteFile)),
		)
		closeErr := file.Close()
		if deleteErr == nil && closeErr == nil {
			return nil
		}
		if time.Now().Before(deadline) && (errors.Is(deleteErr, windows.ERROR_SHARING_VIOLATION) || errors.Is(deleteErr, windows.ERROR_LOCK_VIOLATION)) {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if deleteErr != nil {
			return fmt.Errorf("delete one-shot update plan by handle: %w", deleteErr)
		}
		return fmt.Errorf("close consumed update plan: %w", closeErr)
	}
}

// The helper is copied from this running binary. Preserve old plans' native
// grace, while authenticating Docker's larger cleanup allowance in the plan.
func (plan windowsUpdatePlan) parentGrace() time.Duration {
	if plan.ParentGraceMillis == 0 {
		return windowsUpdateParentGrace
	}
	return time.Duration(plan.ParentGraceMillis) * time.Millisecond
}

func windowsUpdateRuntimeGrace(shutdownTimeout time.Duration) time.Duration {
	if shutdownTimeout <= windowsUpdateParentGrace {
		return windowsUpdateParentGrace
	}
	// Includes built-in engine closure and helper hand-off scheduling before
	// the host enters its runtime cleanup. Validation keeps this bounded.
	return shutdownTimeout + 30*time.Second
}

func validateWindowsUpdatePlan(plan windowsUpdatePlan, runningHelper string) error {
	if plan.Protocol != windowsUpdateHelperProtocol {
		return errors.New("unsupported update helper plan")
	}
	if plan.ParentGraceMillis != 0 && (plan.ParentGraceMillis < windowsUpdateParentGrace.Milliseconds() || plan.ParentGraceMillis > windowsUpdateMaxParentGrace.Milliseconds()) {
		return errors.New("invalid parent shutdown grace")
	}
	paths := []*string{&plan.Target, &plan.Staged, &plan.Backup, &plan.Helper, &plan.WorkDir}
	for _, value := range paths {
		if *value == "" || !filepath.IsAbs(*value) || filepath.Clean(*value) != *value {
			return errors.New("update helper plan contains a non-canonical path")
		}
	}
	runningHelper, err := filepath.Abs(runningHelper)
	runningInfo, runningErr := os.Stat(runningHelper)
	plannedInfo, plannedErr := os.Stat(plan.Helper)
	if err != nil || runningErr != nil || plannedErr != nil || !os.SameFile(runningInfo, plannedInfo) {
		return errors.New("update helper path does not identify this process")
	}
	if !strings.EqualFold(filepath.Ext(plan.Target), ".exe") {
		return errors.New("invalid update target or backup path")
	}
	if err := selfupdate.ValidateArtifactPath(plan.Target, plan.Backup, selfupdate.ArtifactBackup); err != nil {
		return err
	}
	if err := validateWindowsUpdateFileName(plan.Target, plan.Staged, "update"); err != nil {
		return err
	}
	if err := validateWindowsUpdateFileName(plan.Target, plan.Helper, "update-helper"); err != nil {
		return err
	}
	if plan.OldPID <= 0 || plan.OldCreated <= 0 {
		return errors.New("invalid old application PID")
	}
	if len(plan.OldChildren) > 4096 {
		return errors.New("too many old application child processes")
	}
	seenPIDs := make(map[int]struct{}, len(plan.OldChildren))
	for _, child := range plan.OldChildren {
		if child.PID <= 0 || child.Created <= 0 || child.PID == plan.OldPID || child.PID == os.Getpid() {
			return errors.New("invalid old application child PID")
		}
		if _, exists := seenPIDs[child.PID]; exists {
			return errors.New("duplicate old application child PID")
		}
		seenPIDs[child.PID] = struct{}{}
	}
	if !windowsUpdateVersionRE.MatchString(plan.Version) ||
		!windowsUpdateSHA256RE.MatchString(plan.StagedSHA256) ||
		!windowsUpdateSHA256RE.MatchString(plan.OldSHA256) ||
		!windowsUpdateSHA256RE.MatchString(plan.HelperSHA256) ||
		plan.StagedSize <= 0 || plan.OldSize <= 0 || plan.HelperSize <= 0 {
		return errors.New("invalid update helper file identity")
	}
	if plan.HTTPPort < 0 || plan.HTTPPort > 65535 {
		return errors.New("invalid update HTTP port")
	}
	if len(plan.Args) > 256 {
		return errors.New("too many restart arguments")
	}
	for _, arg := range plan.Args {
		if len(arg) > 32767 || strings.IndexByte(arg, 0) >= 0 || arg == windowsUpdateHelperFlag {
			return errors.New("invalid restart argument")
		}
	}
	return nil
}

func validateWindowsUpdateFileName(target, candidate, kind string) error {
	return selfupdate.ValidateArtifactPath(target, candidate, kind)
}

func executeWindowsUpdatePlan(plan windowsUpdatePlan, parentGrace, healthTimeout, stability time.Duration) error {
	// The original CWD is part of the authenticated plan, but it is not part of
	// the installation and may legitimately disappear while the helper waits
	// for the old process. Resolve it before any swap so both the replacement
	// and rollback paths always have a usable launch directory.
	plan.WorkDir = resolveUpdateRestartDirectory(plan.WorkDir, plan.Target)
	if err := waitForOldWindowsApplication(
		windowsProcessIdentity{PID: plan.OldPID, Created: plan.OldCreated},
		plan.OldChildren,
		parentGrace,
	); err != nil {
		return fmt.Errorf("wait for old application: %w", err)
	}

	updateLock, err := waitForWindowsUpdateLock(plan.Target, windowsUpdateLockWait)
	if err != nil {
		// Nothing has been touched yet, so the untouched target is still the
		// version the user should get back rather than no application at all.
		return recoverWindowsUpdate(plan, err)
	}
	defer updateLock.Close()

	if err := verifyWindowsUpdateFile(plan.Helper, plan.HelperSize, plan.HelperSHA256); err != nil {
		return recoverWindowsUpdate(plan, fmt.Errorf("update helper changed: %w", err))
	}
	if err := verifyWindowsUpdateFile(plan.Target, plan.OldSize, plan.OldSHA256); err != nil {
		return recoverWindowsUpdate(plan, fmt.Errorf("current executable changed: %w", err))
	}
	if err := verifyWindowsUpdateFile(plan.Staged, plan.StagedSize, plan.StagedSHA256); err != nil {
		return recoverWindowsUpdate(plan, fmt.Errorf("staged update changed: %w", err))
	}

	if err := selfupdate.Swap(plan.Staged, plan.Target, plan.Backup); err != nil {
		// MoveFileEx can report failure once the target already carries the
		// staged image, so only the on-disk identity distinguishes a committed
		// replacement from an uncommitted one.
		if verifyWindowsUpdateFile(plan.Target, plan.StagedSize, plan.StagedSHA256) == nil {
			log.Printf("Replacement committed with filesystem warning: %v", err)
		} else {
			return recoverWindowsUpdate(plan, fmt.Errorf("activate staged executable: %w", err))
		}
	}

	healthPath, err := reserveHealthPath(plan.Target)
	if err != nil {
		return rollbackWindowsUpdate(plan, fmt.Errorf("reserve health marker: %w", err))
	}
	healthAccepted := false
	defer func() {
		if !healthAccepted {
			removeHealthFiles(healthPath)
		}
	}()
	if err := selfupdate.VerifyExecutable(plan.Target, plan.StagedSize, plan.StagedSHA256); err != nil {
		return rollbackWindowsUpdate(plan, fmt.Errorf("verify activated replacement before launch: %w", err))
	}

	cmd := exec.Command(plan.Target, plan.Args...)
	cmd.Dir = plan.WorkDir
	cmd.SysProcAttr = windowsUpdateTargetProcAttr()
	cmd.Env = withHostRestartGateBypass(withUpdateHTTPPortEnv(cleanWindowsUpdateEnvironment(os.Environ(), healthPath, plan.Helper), plan.HTTPPort))
	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		return rollbackWindowsUpdate(plan, fmt.Errorf("start replacement: %w", err))
	}
	trackUpdateProcessTree(cmd, plan.Target, startedAt)
	defer releaseUpdateProcessTree(cmd)
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
		close(exitCh)
	}()
	if err := selfupdate.WaitVerifiedHealth(healthPath, exitCh, healthTimeout, stability, plan.Version, cmd.Process.Pid); err != nil {
		cause := fmt.Errorf("replacement failed health check: %w", err)
		if terminateErr := terminateUpdateProcess(cmd, exitCh, 15*time.Second); terminateErr != nil {
			// Never overwrite the executable while a replacement may still be
			// running from it. Retain both target and backup for recovery.
			return errors.Join(cause, fmt.Errorf("stop unhealthy replacement before rollback: %w", terminateErr))
		}
		return rollbackWindowsUpdate(plan, cause)
	}
	if err := selfupdate.AcceptHealth(healthPath); err != nil {
		// The replacement is proven healthy. Keeping .old for the next normal
		// startup is safer than rolling back a working release.
		log.Printf("Replacement healthy but backup acknowledgement failed: %v", err)
	} else {
		healthAccepted = true
	}
	return nil
}

func rollbackWindowsUpdate(plan windowsUpdatePlan, cause error) error {
	if err := selfupdate.VerifyRollbackBackup(plan.Target, plan.Backup, plan.OldSize, plan.OldSHA256); err != nil {
		return errors.Join(cause, fmt.Errorf("verify rollback backup: %w", err))
	}
	if err := windowsRollbackFiles(plan.Target, plan.Backup); err != nil {
		if !selfupdate.IsCommittedError(err) {
			return errors.Join(cause, fmt.Errorf("rollback replacement: %w", err))
		}
		// The backup is already active. Treat the failed durability sync as a
		// warning and relaunch it; returning here would leave the desktop closed.
		log.Printf("Rollback durability warning: %v", err)
	}
	if err := selfupdate.VerifyExecutable(plan.Target, plan.OldSize, plan.OldSHA256); err != nil {
		return errors.Join(cause, fmt.Errorf("verify restored executable: %w", err))
	}
	cmd := exec.Command(plan.Target, plan.Args...)
	cmd.Dir = plan.WorkDir
	cmd.SysProcAttr = windowsUpdateTargetProcAttr()
	cmd.Env = withHostRestartGateBypass(withUpdateHTTPPortEnv(cleanWindowsUpdateEnvironment(os.Environ(), "", plan.Helper), plan.HTTPPort))
	if err := cmd.Start(); err != nil {
		return errors.Join(cause, fmt.Errorf("relaunch previous version: %w", err))
	}
	_ = cmd.Process.Release()
	return cause
}

func recoverWindowsUpdate(plan windowsUpdatePlan, cause error) error {
	// Swap did not commit (or was never attempted), so the exact target path
	// is still the safest recovery candidate. Never search or kill by basename.
	if err := selfupdate.VerifyExecutable(plan.Target, plan.OldSize, plan.OldSHA256); err != nil {
		return errors.Join(cause, fmt.Errorf("verify recovery executable: %w", err))
	}
	cmd := exec.Command(plan.Target, plan.Args...)
	cmd.Dir = plan.WorkDir
	cmd.SysProcAttr = windowsUpdateTargetProcAttr()
	cmd.Env = withHostRestartGateBypass(withUpdateHTTPPortEnv(cleanWindowsUpdateEnvironment(os.Environ(), "", plan.Helper), plan.HTTPPort))
	if err := cmd.Start(); err != nil {
		return errors.Join(cause, fmt.Errorf("relaunch current executable: %w", err))
	}
	_ = cmd.Process.Release()
	return cause
}

type trackedWindowsProcess struct {
	pid    int
	handle windows.Handle
}

// waitForOldWindowsApplication gives normal shutdown a bounded grace period.
// If it stalls, it terminates the exact old PID and the snapshotted descendant
// PIDs. The helper itself is excluded explicitly; basename-wide taskkill is
// never used.
func waitForOldWindowsApplication(parentIdentity windowsProcessIdentity, initialChildren []windowsProcessIdentity, grace time.Duration) error {
	parent, err := openVerifiedWindowsProcess(parentIdentity)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		terminateTrackedWindowsProcesses(openTrackedWindowsProcesses(initialChildren))
		return nil // The process exited before the helper opened its handle.
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(parent)

	children := openTrackedWindowsProcesses(initialChildren)
	defer func() { closeTrackedWindowsProcesses(children) }()
	waitMillis := uint32(grace / time.Millisecond)
	if grace <= 0 {
		waitMillis = 0
	}
	event, err := windows.WaitForSingleObject(parent, waitMillis)
	if err != nil {
		return err
	}
	switch event {
	case windows.WAIT_OBJECT_0:
		// The descendants have already had the same grace period as the parent.
		// Stop only those exact handles that survived normal shutdown so stale
		// module listeners cannot poison the replacement's health check.
		terminateTrackedWindowsProcesses(children)
		return nil
	case uint32(windows.WAIT_TIMEOUT):
		// Include descendants created while shutdown was in progress, while
		// excluding this helper and anything it may have spawned.
		more := openTrackedWindowsProcesses(snapshotWindowsDescendantIdentities(parentIdentity.PID, os.Getpid()))
		children = mergeTrackedWindowsProcesses(children, more)
		terminateTrackedWindowsProcesses(children)
		if err := windows.TerminateProcess(parent, 1); err != nil && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return fmt.Errorf("terminate stuck old application: %w", err)
		}
		parentEvent, err := windows.WaitForSingleObject(parent, 5000)
		if err != nil {
			return fmt.Errorf("wait for terminated old application: %w", err)
		}
		if parentEvent != windows.WAIT_OBJECT_0 {
			return errors.New("old application did not terminate")
		}
		return nil
	default:
		return fmt.Errorf("unexpected process wait result %#x", event)
	}
}

type windowsProcessLink struct{ pid, parent int }

// addWindowsDescendants adds every process started, directly or not, by one of
// pids. Windows gives the number of a parent that is gone to another program,
// so a process older than its recorded parent is not its child.
func addWindowsDescendants(pids map[int]bool, links []windowsProcessLink, created func(pid int) int64) {
	for changed := true; changed; {
		changed = false
		for _, link := range links {
			if !pids[link.parent] || pids[link.pid] {
				continue
			}
			if parent := created(link.parent); parent > 0 && created(link.pid) >= parent {
				pids[link.pid] = true
				changed = true
			}
		}
	}
}

func snapshotWindowsDescendantIdentities(rootPID, excludeRootPID int) []windowsProcessIdentity {
	snapshotStarted := time.Now().UnixNano()
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snapshot)
	var links []windowsProcessLink
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	if err := windows.Process32First(snapshot, &entry); err != nil {
		return nil
	}
	for {
		links = append(links, windowsProcessLink{pid: int(entry.ProcessID), parent: int(entry.ParentProcessID)})
		if err := windows.Process32Next(snapshot, &entry); err != nil {
			break
		}
	}
	started := map[int]int64{}
	created := func(pid int) int64 {
		at, known := started[pid]
		if !known {
			if identity, err := windowsProcessIdentityForPID(pid); err == nil {
				at = identity.Created
			}
			started[pid] = at
		}
		return at
	}
	descendants := map[int]bool{rootPID: true}
	addWindowsDescendants(descendants, links, created)
	excluded := map[int]bool{}
	if excludeRootPID > 0 {
		excluded[excludeRootPID] = true
	}
	// A browser first started by a link in the app or in a module descends from
	// it, but its windows are the user's.
	browsers := defaultBrowserImages()
	for pid := range descendants {
		if pid != rootPID && windowsProcessRunsImage(pid, browsers) {
			excluded[pid] = true
		}
	}
	addWindowsDescendants(excluded, links, created)
	for pid := range excluded {
		delete(descendants, pid)
	}
	delete(descendants, rootPID)
	out := make([]windowsProcessIdentity, 0, len(descendants))
	for pid := range descendants {
		identity, err := windowsProcessIdentityForPID(pid)
		// A PID reused after the process snapshot belongs to a different
		// process. Its creation time is necessarily newer than this snapshot.
		if err == nil && identity.Created <= snapshotStarted {
			out = append(out, identity)
		}
	}
	return out
}

var procAssocQueryString = windows.NewLazySystemDLL("shlwapi.dll").NewProc("AssocQueryStringW")

// defaultBrowserImages names the programs that open http and https links.
var defaultBrowserImages = func() []string {
	const (
		assocIsProtocol    = 0x1000
		assocStrExecutable = 2
	)
	var images []string
	for _, scheme := range []string{"http", "https"} {
		name, err := windows.UTF16PtrFromString(scheme)
		if err != nil {
			continue
		}
		var image [windows.MAX_LONG_PATH]uint16
		size := uint32(len(image))
		result, _, _ := procAssocQueryString.Call(assocIsProtocol, assocStrExecutable, uintptr(unsafe.Pointer(name)), 0,
			uintptr(unsafe.Pointer(&image[0])), uintptr(unsafe.Pointer(&size)))
		if result == 0 {
			images = append(images, windows.UTF16ToString(image[:]))
		}
	}
	return images
}

func windowsProcessRunsImage(pid int, images []string) bool {
	if len(images) == 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	actual, err := windowsProcessImagePath(handle)
	return err == nil && slices.ContainsFunc(images, func(image string) bool { return sameWindowsProcessImage(actual, image) })
}

func windowsProcessIdentityForPID(pid int) (windowsProcessIdentity, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return windowsProcessIdentity{}, err
	}
	defer windows.CloseHandle(h)
	created, err := windowsProcessCreationTime(h)
	if err != nil {
		return windowsProcessIdentity{}, err
	}
	return windowsProcessIdentity{PID: pid, Created: created}, nil
}

func windowsProcessCreationTime(handle windows.Handle) (int64, error) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return 0, err
	}
	return created.Nanoseconds(), nil
}

func openVerifiedWindowsProcess(identity windowsProcessIdentity) (windows.Handle, error) {
	h, err := windows.OpenProcess(
		windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		uint32(identity.PID),
	)
	if err != nil {
		return 0, err
	}
	created, err := windowsProcessCreationTime(h)
	if err != nil {
		_ = windows.CloseHandle(h)
		return 0, err
	}
	if created != identity.Created {
		_ = windows.CloseHandle(h)
		return 0, windows.ERROR_INVALID_PARAMETER
	}
	return h, nil
}

func openTrackedWindowsProcesses(identities []windowsProcessIdentity) []trackedWindowsProcess {
	tracked := make([]trackedWindowsProcess, 0, len(identities))
	for _, identity := range identities {
		if identity.PID <= 0 || identity.PID == os.Getpid() {
			continue
		}
		h, err := openVerifiedWindowsProcess(identity)
		if err == nil {
			tracked = append(tracked, trackedWindowsProcess{pid: identity.PID, handle: h})
		}
	}
	return tracked
}

func mergeTrackedWindowsProcesses(a, b []trackedWindowsProcess) []trackedWindowsProcess {
	seen := make(map[int]struct{}, len(a)+len(b))
	for _, process := range a {
		seen[process.pid] = struct{}{}
	}
	for _, process := range b {
		if _, exists := seen[process.pid]; exists {
			_ = windows.CloseHandle(process.handle)
			continue
		}
		seen[process.pid] = struct{}{}
		a = append(a, process)
	}
	return a
}

func terminateTrackedWindowsProcesses(processes []trackedWindowsProcess) {
	for _, process := range processes {
		event, err := windows.WaitForSingleObject(process.handle, 0)
		if err == nil && event == uint32(windows.WAIT_TIMEOUT) {
			_ = windows.TerminateProcess(process.handle, 1)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, process := range processes {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		_, _ = windows.WaitForSingleObject(process.handle, uint32(remaining/time.Millisecond))
	}
}

func closeTrackedWindowsProcesses(processes []trackedWindowsProcess) {
	for _, process := range processes {
		_ = windows.CloseHandle(process.handle)
	}
}

// waitForWindowsUpdateLock is reached only after the old application is gone,
// so its own lock handle is already closed. Anything still holding the lock is
// a third party, and waiting on it forever would strand the user with no
// window open and no version started. The bound turns that into a reported
// failure the recovery path can act on.
func waitForWindowsUpdateLock(target string, wait time.Duration) (*selfupdate.UpdateLock, error) {
	deadline := time.Now().Add(wait)
	for {
		lock, err := selfupdate.AcquireUpdateLock(target)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, selfupdate.ErrUpdateInProgress) {
			return nil, fmt.Errorf("acquire update lock: %w", err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf(
				"acquire update lock: %s is still held after %s: %w",
				"."+filepath.Base(target)+".update.lock", wait, err,
			)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func hashWindowsUpdateFile(path string) (int64, string, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return 0, "", err
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.Mode().IsRegular() {
		return 0, "", errors.New("not a direct regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return 0, "", errors.New("not a non-empty regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return 0, "", err
	}
	return info.Size(), hex.EncodeToString(h.Sum(nil)), nil
}

func verifyWindowsUpdateFile(path string, expectedSize int64, expectedSHA string) error {
	size, digest, err := hashWindowsUpdateFile(path)
	if err != nil {
		return err
	}
	if size != expectedSize {
		return fmt.Errorf("size %d does not match %d", size, expectedSize)
	}
	if !strings.EqualFold(digest, expectedSHA) {
		return errors.New("sha256 does not match")
	}
	return nil
}

func cleanWindowsUpdateEnvironment(env []string, healthPath, helperCleanup string) []string {
	env = withoutHostRestartGateBypass(env)
	blocked := []string{strings.ToUpper(selfupdate.HealthEnv) + "=", strings.ToUpper(windowsUpdateHelperCleanup) + "="}
	out := make([]string, 0, len(env)+2)
	for _, item := range env {
		upper := strings.ToUpper(item)
		if strings.HasPrefix(upper, blocked[0]) || strings.HasPrefix(upper, blocked[1]) {
			continue
		}
		out = append(out, item)
	}
	if healthPath != "" {
		out = append(out, selfupdate.HealthEnv+"="+healthPath)
	}
	if helperCleanup != "" {
		out = append(out, windowsUpdateHelperCleanup+"="+helperCleanup)
	}
	return out
}

// cleanupCompletedUpdateHelper is called by both the healthy replacement and
// a rolled-back previous version. It deletes only the exact helper path passed
// by the parent after validating its portable path (or the released legacy
// target-adjacent hand-off contract).
func cleanupCompletedUpdateHelper(target string) {
	helper := os.Getenv(windowsUpdateHelperCleanup)
	_ = os.Unsetenv(windowsUpdateHelperCleanup)
	target, targetErr := filepath.Abs(target)
	if targetErr != nil {
		return
	}
	if helper != "" {
		helper, helperErr := filepath.Abs(helper)
		if helperErr == nil {
			switch {
			case validateWindowsUpdateFileName(target, helper, selfupdate.ArtifactUpdateHelper) == nil:
				go removeWindowsUpdateHelperWithRetry(target, helper)
			case selfupdate.ValidateLegacyArtifactPath(target, helper, selfupdate.ArtifactUpdateHelper) == nil:
				// Capture synchronously: the v0.6.65 helper cannot receive this
				// child's health signal yet, so its existing lock name and handle
				// are still available. The asynchronous retry keeps that handle
				// after v0.6.65 unlinks the name during release.
				cleanup, captureErr := selfupdate.CaptureLegacyHelperCleanup(target, helper)
				if captureErr == nil && cleanup != nil {
					go removeLegacyWindowsUpdateHelperWithRetry(cleanup)
				}
			}
		}
	}
	go func() {
		stale := time.Now().Add(-10 * time.Minute)
		artifactDir, exists, artifactErr := selfupdate.ExistingArtifactDirectory(target)
		if artifactErr != nil || !exists {
			return
		}
		lock, lockErr := selfupdate.AcquireUpdateLock(target)
		if lockErr != nil {
			return
		}
		defer lock.Close()
		cleanupStaleWindowsUpdateHelpers(target, artifactDir, stale, false)
		if lock.OwnsLegacyLock() {
			cleanupStaleWindowsUpdateHelpers(target, filepath.Dir(target), stale, true)
		}
	}()
}

func cleanupStaleWindowsUpdateHelpers(target, directory string, stale time.Time, legacy bool) {
	for _, artifact := range []struct {
		pattern string
		kind    string
	}{
		{pattern: "." + filepath.Base(target) + ".update-helper-*.exe", kind: selfupdate.ArtifactUpdateHelper},
		{pattern: "." + filepath.Base(target) + ".update-plan-*.json", kind: selfupdate.ArtifactUpdatePlan},
	} {
		matches, _ := filepath.Glob(filepath.Join(directory, artifact.pattern))
		for _, match := range matches {
			validateErr := selfupdate.ValidateArtifactPath(target, match, artifact.kind)
			if legacy {
				validateErr = selfupdate.ValidateLegacyArtifactPath(target, match, artifact.kind)
			}
			if info, err := os.Lstat(match); err == nil && validateErr == nil && info.Mode().IsRegular() && info.ModTime().Before(stale) {
				_ = os.Remove(match)
			}
		}
	}
}

func removeLegacyWindowsUpdateHelperWithRetry(cleanup *selfupdate.LegacyHelperCleanup) {
	if cleanup == nil {
		return
	}
	defer cleanup.Close()
	_ = cleanup.CleanupAfterRelease(90 * time.Second)
}

func removeWindowsUpdateHelperWithRetry(target, helper string) {
	deadline := time.Now().Add(90 * time.Second)
	for {
		if err := os.Remove(helper); err == nil || errors.Is(err, os.ErrNotExist) {
			_ = selfupdate.RemoveArtifactDirectoryIfEmpty(target)
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}
