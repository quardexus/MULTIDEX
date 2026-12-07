//go:build !windows && !darwin && !linux

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import "runtime"

func newOSKeyStore() (keyStore, string, string) {
	return nil, "", "Multidex supports no OS key store on " + runtime.GOOS
}
