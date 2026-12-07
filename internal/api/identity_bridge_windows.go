//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func withIdentityBridge(securityDir string, raw []byte, use func(string) error) error {
	return withIdentityBridgeDeadline(securityDir, raw, use, 5*time.Second)
}

func withIdentityBridgeDeadline(securityDir string, raw []byte, use func(string) error, timeout time.Duration) error {
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		return err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	// qsign currently accepts only a path. A one-shot named pipe satisfies its
	// os.ReadFile contract without ever materializing plaintext on disk. This
	// also avoids a Windows limitation where a FILE_FLAG_DELETE_ON_CLOSE file
	// cannot be reopened by Go's os.ReadFile (it omits FILE_SHARE_DELETE).
	path := `\\.\pipe\multidex-qsign-` + hex.EncodeToString(nonce[:])
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid.String()
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + sid + ")")
	if err != nil {
		return err
	}
	attributes := &windows.SecurityAttributes{
		Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor,
	}
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	bufferSize := uint32(len(raw))
	if bufferSize < 4096 {
		bufferSize = 4096
	}
	handle, err := windows.CreateNamedPipe(pathPtr,
		windows.PIPE_ACCESS_OUTBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1, bufferSize, 0, 0, attributes)
	if err != nil {
		return err
	}
	owner := &identityPipeOwner{}
	// Cleanup can exceptionally outlive this function. The worker must never
	// retain a caller-owned slice which the caller may clear or reuse on return.
	ownedRaw := append([]byte(nil), raw...)
	cancelled := make(chan struct{})
	var cancelOnce sync.Once
	cancel := func() { cancelOnce.Do(func() { close(cancelled) }) }
	timer := time.AfterFunc(timeout, cancel)
	defer timer.Stop()
	served := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		// Only this worker ever closes the pipe, after its last native call has
		// returned. Cancellation must not close a handle under Connect/Write/Flush.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		defer clear(ownedRaw)
		defer windows.CloseHandle(handle)
		defer owner.releaseThread()
		if err := owner.attachThread(); err != nil {
			served <- err
			return
		}
		served <- owner.serve(handle, ownedRaw)
	}()
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		select {
		case <-cancelled:
		case <-done:
			return
		}
		// Cancellation can arrive after the worker checks its state but before
		// the syscall starts. Retry on this dedicated thread until it has left IO.
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			owner.cancel()
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	// A callback panic must also request cancellation. Even exceptional cleanup
	// never closes an in-use handle. A stuck kernel operation retains its owner.
	cleanupPending := false
	defer func() {
		cancel()
		if cleanupPending {
			return
		}
		select {
		case <-cancelDone:
		case <-time.After(time.Second):
		}
	}()
	useErr := use(path)
	if useErr != nil {
		cancel()
	}
	select {
	case <-done:
	case <-cancelled:
		select {
		case <-done:
		case <-time.After(time.Second):
			cleanupPending = true
			if useErr != nil {
				return fmt.Errorf("qsign bridge cleanup is still pending: %w", useErr)
			}
			return fmt.Errorf("qsign bridge cleanup is still pending after cancellation")
		}
	}
	serverErr := <-served
	if useErr != nil {
		return useErr
	}
	return serverErr
}

var identityCancelSynchronousIO = windows.NewLazySystemDLL("kernel32.dll").NewProc("CancelSynchronousIo")

// Pipe IO runs on one locked OS thread. The duplicate is owned by this bridge;
// cancel/release are serialized so Windows never sees a stale thread handle.
type identityPipeOwner struct {
	mu        sync.Mutex
	thread    windows.Handle
	cancelled bool
}

func (o *identityPipeOwner) attachThread() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cancelled {
		return context.Canceled
	}
	process := windows.CurrentProcess()
	return windows.DuplicateHandle(process, windows.CurrentThread(), process, &o.thread, windows.THREAD_TERMINATE, false, 0)
}

func (o *identityPipeOwner) releaseThread() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.thread != 0 {
		_ = windows.CloseHandle(o.thread)
		o.thread = 0
	}
}

func (o *identityPipeOwner) cancel() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cancelled = true
	if o.thread != 0 {
		_, _, _ = identityCancelSynchronousIO.Call(uintptr(o.thread))
	}
}

func (o *identityPipeOwner) call(operation func() error) error {
	o.mu.Lock()
	cancelled := o.cancelled
	o.mu.Unlock()
	if cancelled {
		return context.Canceled
	}
	return operation()
}

func (o *identityPipeOwner) serve(handle windows.Handle, raw []byte) error {
	if err := o.call(func() error { return windows.ConnectNamedPipe(handle, nil) }); err != nil && err != windows.ERROR_PIPE_CONNECTED {
		return err
	}
	for written := 0; written < len(raw); {
		var count uint32
		if err := o.call(func() error { return windows.WriteFile(handle, raw[written:], &count, nil) }); err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("qsign bridge wrote zero bytes")
		}
		written += int(count)
	}
	// EOF follows only after the client consumed all bytes. DisconnectNamedPipe
	// would discard unread bytes and surface PIPE_NOT_CONNECTED to os.ReadFile.
	return o.call(func() error { return windows.FlushFileBuffers(handle) })
}

func purgeIdentityBridgeFiles(securityDir string) error {
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		return err
	}
	for _, pattern := range []string{".qsign-bridge-*", ".identity-plaintext-*", ".identity-create-*"} {
		matches, err := filepath.Glob(filepath.Join(securityDir, pattern))
		if err != nil {
			return err
		}
		for _, path := range matches {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove stale bridge %s: %w", filepath.Base(path), err)
			}
		}
	}
	return nil
}
