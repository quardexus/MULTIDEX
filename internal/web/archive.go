// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package web

import (
	"archive/zip"
	"bytes"
	"io"
	"io/fs"
	"sync"
)

type archiveFS struct {
	reader *zip.Reader
	files  map[string]*archiveEntry
}
type archiveEntry struct {
	file *zip.File
	once sync.Once
	data []byte
	err  error
}
type archiveFile struct {
	*bytes.Reader
	info fs.FileInfo
}

func (f *archiveFile) Close() error               { return nil }
func (f *archiveFile) Stat() (fs.FileInfo, error) { return f.info, nil }

func openArchive(data []byte) (fs.FS, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	f := &archiveFS{reader: z, files: make(map[string]*archiveEntry, len(z.File))}
	for _, entry := range z.File {
		if !entry.FileInfo().IsDir() {
			f.files[entry.Name] = &archiveEntry{file: entry}
		}
	}
	return f, nil
}

func (f *archiveFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	entry := f.files[name]
	if entry == nil {
		return f.reader.Open(name)
	}
	// Decompress once per requested file, then support independent seeking
	// readers for FileServer ranges. WOFF2 entries are already compressed.
	entry.once.Do(func() {
		r, err := entry.file.Open()
		if err != nil {
			entry.err = err
			return
		}
		defer r.Close()
		entry.data, entry.err = io.ReadAll(r)
	})
	if entry.err != nil {
		return nil, entry.err
	}
	return &archiveFile{Reader: bytes.NewReader(entry.data), info: entry.file.FileInfo()}, nil
}
