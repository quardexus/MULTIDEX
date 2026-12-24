// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"errors"
	"io/fs"
	"log"
	"path/filepath"

	"github.com/quardexus/multidex/internal/securematerial"
)

// openStateFile opens saved state that Multidex can live without. A damaged
// file is put aside and replaced by an empty one: it must not stop the start.
func openStateFile[T any](path string, open func(path string) (T, error)) (T, error) {
	state, err := open(path)
	var unread *fs.PathError
	if err == nil || errors.As(err, &unread) { // a file nobody could read may be whole
		return state, err
	}
	aside, moveErr := securematerial.MoveAside(path)
	if moveErr != nil {
		return state, errors.Join(err, moveErr)
	}
	log.Printf("Warning: %s is damaged and starts empty; the old file is kept as %s: %v", filepath.Base(path), filepath.Base(aside), err)
	return open(path)
}
