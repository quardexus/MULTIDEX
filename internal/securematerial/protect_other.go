//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"encoding/base64"
	"strings"
)

// Multidex 0.7 kept values on Linux and macOS as "user-file-v1:" (base64 in
// owner-only files, not encrypted). Until the one-time migration (see
// migration.go) the old files are still written in that format, so that 0.7
// reads them after a rollback; the new files hold only keystore-v1 values.

func sealLegacy(plain []byte) (string, error) {
	return userFilePrefix + base64.RawStdEncoding.EncodeToString(plain), nil
}

// openDPAPI: a DPAPI value comes from a Windows installation and its key is
// not on this computer; a value that is not even valid base64 is damaged.
func openDPAPI(encoded string) ([]byte, error) {
	ciphertext, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encoded, dpapiPrefix))
	if err != nil || len(ciphertext) == 0 {
		return nil, corrupt("decode protected user secret")
	}
	return nil, lockedKeyMissing("a DPAPI value opens only for its Windows user")
}
