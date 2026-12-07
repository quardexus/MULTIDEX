// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"github.com/quardexus/multidex/internal/securematerial"
)

// Paths consist only of host-generated session/file IDs. Reject symbolic links
// and Windows junctions at every component beneath the configured storage root.
func attachmentDirectoryPath(root string, create bool, parts ...string) (string, error) {
	current := root
	for index := -1; index < len(parts); index++ {
		if index >= 0 {
			current = filepath.Join(current, parts[index])
		}
		info, err := os.Lstat(current)
		if os.IsNotExist(err) && create && index >= 0 {
			if err = os.Mkdir(current, 0700); err == nil || os.IsExist(err) {
				info, err = os.Lstat(current)
			}
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isMemoryReparsePoint(info) {
			return "", &Error{Code: "storage", Detail: "attachment path is not a plain directory"}
		}
	}
	return current, nil
}

func readAttachmentBytes(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || isMemoryReparsePoint(info) || info.Size() < 0 || info.Size() > limit {
		return nil, &Error{Code: "storage", Detail: "attachment is not a bounded regular file"}
	}
	return securematerial.ReadBounded(path, limit)
}

type attachmentReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r attachmentReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(data)
}
