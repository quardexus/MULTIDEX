//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"os"
)

func prepareGoBuildDirectory(_ context.Context, a Artifact) (string, func() error, error) {
	return a.TreeDir, func() error { return nil }, nil
}

func managedGoTempRoot() (string, error) { return os.TempDir(), nil }
