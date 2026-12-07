// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package hostlog keeps the host's append-only logs bounded: the current file
// is capped at MaxBytes and at most Generations rotated copies stay beside it
// as <name>.1 (newest) to <name>.3 (oldest).
package hostlog

import (
	"errors"
	"os"
	"strconv"
	"sync"
)

const (
	MaxBytes    int64 = 16 << 20
	Generations       = 3
	// After a failed rotation the next attempt waits for this much more
	// output instead of retrying on every line.
	retryBytes int64 = 1 << 20
	// The current file is moved here first, so a file that cannot be moved
	// never shifts the older copies.
	stagingSuffix = ".rotating"
)

// GenerationPath names the n-th rotated copy of path; 1 is the newest.
func GenerationPath(path string, n int) string {
	return path + "." + strconv.Itoa(n)
}

// Writer appends to one log file. Rotation stays off until EnableRotation,
// because only the process that owns the installation may rename a log that
// another process can still be writing.
type Writer struct {
	mu         sync.Mutex
	path       string
	file       *os.File
	size       int64
	maxBytes   int64
	retryAfter int64
	rotate     bool
	retryAt    int64
	closed     bool
	rename     func(oldpath, newpath string) error
}

// Open appends to path, creating it with owner-only permissions.
func Open(path string) (*Writer, error) {
	file, err := openAppend(path)
	if err != nil {
		return nil, err
	}
	return &Writer{path: path, file: file, size: fileSize(file), maxBytes: MaxBytes, retryAfter: retryBytes, rename: os.Rename}, nil
}

func openAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

func fileSize(file *os.File) int64 {
	if info, err := file.Stat(); err == nil {
		return info.Size()
	}
	return 0
}

// EnableRotation lets later writes rotate the file once it is full.
func (w *Writer) EnableRotation() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.rotate = true
	w.mu.Unlock()
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.rotate && w.file != nil && w.size > 0 && w.size+int64(len(p)) > w.maxBytes && w.size >= w.retryAt {
		w.rotateLocked()
	}
	if w.file == nil {
		file, err := openAppend(w.path)
		if err != nil {
			return 0, err
		}
		w.file, w.size = file, fileSize(file)
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

// Windows cannot rename a file this process holds open, so the handle is
// closed first and reopened afterwards. A file that could not be moved is
// reopened and simply keeps growing for a while; no line is lost.
func (w *Writer) rotateLocked() {
	_ = w.file.Close()
	w.file = nil
	moved := shiftGenerations(w.path, w.rename) == nil
	file, err := openAppend(w.path)
	if err != nil && moved {
		file, err = openAppend(GenerationPath(w.path, 1))
	}
	if err != nil {
		return
	}
	w.file, w.size, w.retryAt = file, fileSize(file), 0
	if !moved || w.size >= w.maxBytes {
		w.retryAt = w.size + w.retryAfter
	}
}

// Close releases the file; later writes fail as they would on a closed file.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// RotateIfFull moves a log that reached MaxBytes into the rotated copies. The
// daemon launcher calls it before it hands a fresh handle to its child, which
// then writes without any size check.
func RotateIfFull(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < MaxBytes {
		return nil
	}
	return shiftGenerations(path, os.Rename)
}

func shiftGenerations(path string, rename func(string, string) error) error {
	staging := path + stagingSuffix
	// An earlier rotation stopped after its first move; place that file first.
	if _, err := os.Lstat(staging); err == nil {
		if err := placeNewest(path, staging, rename); err != nil {
			return err
		}
	}
	if err := rename(path, staging); err != nil {
		return err
	}
	return placeNewest(path, staging, rename)
}

// placeNewest ages every copy by one step and moves staging to .1. A failed
// step stops it, so no copy is ever moved over one that was not shifted.
func placeNewest(path, staging string, rename func(string, string) error) error {
	for n := Generations - 1; n >= 1; n-- {
		if err := rename(GenerationPath(path, n), GenerationPath(path, n+1)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return rename(staging, GenerationPath(path, 1))
}
