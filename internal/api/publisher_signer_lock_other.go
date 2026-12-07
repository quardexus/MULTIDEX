//go:build !windows && !linux && !darwin

// SPDX-License-Identifier: BSD-3-Clause
package api

import (
	"errors"
	"os"
)

func tryPublisherSignerLock(*os.File) (func(), error) {
	return nil, errors.New("publisher signer file locking is unavailable on this platform")
}
