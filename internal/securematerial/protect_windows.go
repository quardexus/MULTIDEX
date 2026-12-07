//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"encoding/base64"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Multidex 0.7 sealed every value with DPAPI of the current Windows user.
// Values of that format keep opening; until the one-time migration (see
// migration.go) the old files are also still written in it, so that 0.7
// reads them after a rollback.

var entropy = []byte("Quardexus Multidex user secrets v1")

func blob(data []byte) windows.DataBlob {
	if len(data) == 0 {
		return windows.DataBlob{}
	}
	return windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
}

func sealLegacy(plain []byte) (string, error) {
	in, extra := blob(plain), blob(entropy)
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, &extra, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return "", lockedUnavailable("DPAPI could not protect the value: " + err.Error())
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(out.Data))))
	ciphertext := append([]byte(nil), unsafe.Slice(out.Data, int(out.Size))...)
	runtime.KeepAlive(plain)
	runtime.KeepAlive(entropy)
	return dpapiPrefix + base64.RawStdEncoding.EncodeToString(ciphertext), nil
}

// openDPAPI opens a value of the 0.7 Windows format. DPAPI cannot tell a
// value of another Windows user or computer from a damaged one; both count
// as locked because the key is not here, which is by far the common case (a
// copied installation) and keeps the value untouched either way.
func openDPAPI(encoded string) ([]byte, error) {
	ciphertext, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encoded, dpapiPrefix))
	if err != nil || len(ciphertext) == 0 {
		return nil, corrupt("decode protected user secret")
	}
	in, extra := blob(ciphertext), blob(entropy)
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, &extra, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, lockedKeyMissing("DPAPI could not open it (sealed for another Windows user or computer, or altered): " + err.Error())
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(out.Data))))
	plain := append([]byte(nil), unsafe.Slice(out.Data, int(out.Size))...)
	runtime.KeepAlive(ciphertext)
	runtime.KeepAlive(entropy)
	return plain, nil
}
