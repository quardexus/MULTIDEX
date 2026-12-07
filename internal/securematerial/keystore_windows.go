//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"context"
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	credTypeGeneric         = 1
	credPersistLocalMachine = 2
	errorNoSuchLogonSession = syscall.Errno(1312)
	credentialUserName      = "Multidex"
	credentialComment       = "Multidex data key: opens the saved secrets of this Windows user's Multidex installations. Deleting it makes them unreadable."
)

var (
	advapi32        = windows.NewLazySystemDLL("advapi32.dll")
	procCredReadW   = advapi32.NewProc("CredReadW")
	procCredWriteW  = advapi32.NewProc("CredWriteW")
	procCredDeleteW = advapi32.NewProc("CredDeleteW")
	procCredFree    = advapi32.NewProc("CredFree")
)

func newOSKeyStore() (keyStore, string, string) {
	return newCredentialManagerStore(credentialTargetName), LocationCredentialManager, ""
}

// newCredentialManagerStore keeps the key in the credential target; its
// creation lock is a named mutex of this logon session derived from target.
func newCredentialManagerStore(target string) *credentialManagerStore {
	name := []byte(target)
	for i, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			name[i] = '-'
		}
	}
	return &credentialManagerStore{target: target, api: windowsCredentials{lockName: `Local\` + string(name) + `.creation`}}
}

// nativeCredential is CREDENTIALW.
type nativeCredential struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        windows.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

type windowsCredentials struct{ lockName string }

func (windowsCredentials) read(target string) ([]byte, error) {
	name, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return nil, err
	}
	var credential *nativeCredential
	result, _, callErr := procCredReadW.Call(uintptr(unsafe.Pointer(name)), credTypeGeneric, 0, uintptr(unsafe.Pointer(&credential)))
	if result == 0 {
		switch callErr {
		case windows.ERROR_NOT_FOUND:
			return nil, errDataKeyNotFound
		case errorNoSuchLogonSession:
			return nil, fmt.Errorf("%w: this process has no logon session with Credential Manager", errNoKeyStore)
		}
		return nil, fmt.Errorf("CredRead: %v", callErr)
	}
	defer procCredFree.Call(uintptr(unsafe.Pointer(credential)))
	if credential.CredentialBlobSize == 0 || credential.CredentialBlob == nil {
		return []byte{}, nil
	}
	return append([]byte(nil), unsafe.Slice(credential.CredentialBlob, int(credential.CredentialBlobSize))...), nil
}

func (windowsCredentials) write(target string, value []byte) error {
	if len(value) == 0 {
		return fmt.Errorf("refusing an empty credential")
	}
	name, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	user, err := windows.UTF16PtrFromString(credentialUserName)
	if err != nil {
		return err
	}
	comment, err := windows.UTF16PtrFromString(credentialComment)
	if err != nil {
		return err
	}
	credential := nativeCredential{
		Type: credTypeGeneric, TargetName: name, Comment: comment,
		CredentialBlobSize: uint32(len(value)), CredentialBlob: &value[0],
		Persist: credPersistLocalMachine, UserName: user,
	}
	result, _, callErr := procCredWriteW.Call(uintptr(unsafe.Pointer(&credential)), 0)
	runtime.KeepAlive(value)
	runtime.KeepAlive(name)
	runtime.KeepAlive(user)
	runtime.KeepAlive(comment)
	if result == 0 {
		if callErr == errorNoSuchLogonSession {
			return fmt.Errorf("%w: this process has no logon session with Credential Manager", errNoKeyStore)
		}
		return fmt.Errorf("CredWrite: %v", callErr)
	}
	return nil
}

// lock takes a named mutex of this logon session. A mutex belongs to the
// thread that acquired it, so the goroutine stays on its thread until unlock.
func (w windowsCredentials) lock(ctx context.Context) (func(), error) {
	name, err := windows.UTF16PtrFromString(w.lockName)
	if err != nil {
		return nil, err
	}
	runtime.LockOSThread()
	handle, err := windows.CreateMutex(nil, false, name)
	if handle == 0 {
		runtime.UnlockOSThread()
		return nil, fmt.Errorf("CreateMutex: %v", err)
	}
	for {
		event, err := windows.WaitForSingleObject(handle, 50)
		switch {
		case err != nil:
			windows.CloseHandle(handle)
			runtime.UnlockOSThread()
			return nil, fmt.Errorf("WaitForSingleObject: %v", err)
		case event == windows.WAIT_OBJECT_0 || event == windows.WAIT_ABANDONED:
			return func() {
				_ = windows.ReleaseMutex(handle)
				_ = windows.CloseHandle(handle)
				runtime.UnlockOSThread()
			}, nil
		}
		select {
		case <-ctx.Done():
			windows.CloseHandle(handle)
			runtime.UnlockOSThread()
			return nil, fmt.Errorf("another process is still creating the key: %v", ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

// deleteCredential removes a credential; only the tests of the real store
// use it, and only for their own test target names.
func deleteCredential(target string) error {
	name, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	result, _, callErr := procCredDeleteW.Call(uintptr(unsafe.Pointer(name)), credTypeGeneric, 0)
	if result == 0 {
		if callErr == windows.ERROR_NOT_FOUND {
			return errDataKeyNotFound
		}
		return fmt.Errorf("CredDelete: %v", callErr)
	}
	return nil
}
