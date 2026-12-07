//go:build windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package installer

import (
	"errors"
	"io/fs"

	"golang.org/x/sys/windows"
)

// removalMayClear reports a refusal caused by a file that another process
// still has open.
func removalMayClear(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_DIR_NOT_EMPTY)
}
