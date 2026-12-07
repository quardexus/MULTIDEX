// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package api

import (
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func isSafeModuleRemovalMarker(info fs.FileInfo) bool {
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}
