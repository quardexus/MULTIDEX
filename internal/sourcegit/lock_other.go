//go:build !windows && !linux && !darwin

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package sourcegit

import (
	"errors"
	"os"
)

func tryLockFile(*os.File) (func(), error) {
	return nil, errors.New("source Git filesystem locking is unavailable on this platform")
}
