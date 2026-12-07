//go:build darwin

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import (
	"os"

	"golang.org/x/sys/unix"
)

// clearDarwinQuarantineFile removes only metadata through the already rooted
// file descriptor. Failure is best-effort: the attribute is not present on
// every install, and package bytes must never be rewritten here.
func clearDarwinQuarantineFile(file *os.File) {
	_ = unix.Fremovexattr(int(file.Fd()), "com.apple.quarantine")
}
