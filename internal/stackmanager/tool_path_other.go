// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
//go:build !windows

package stackmanager

import "path/filepath"

func canonicalExistingPath(path string) (string, error)   { return filepath.EvalSymlinks(path) }
func canonicalToolExecutable(path string) (string, error) { return canonicalExistingPath(path) }
