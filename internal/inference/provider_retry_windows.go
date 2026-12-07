// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"errors"
	"syscall"
)

func isPlatformConnectionReset(err error) bool {
	// Windows socket errors are distinct from Go's POSIX-compatible Errnos.
	return errors.Is(err, syscall.WSAECONNRESET) || errors.Is(err, syscall.WSAECONNABORTED) ||
		errors.Is(err, syscall.ERROR_NETNAME_DELETED)
}
