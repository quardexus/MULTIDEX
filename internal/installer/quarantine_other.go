//go:build !darwin

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package installer

import "os"

func clearDarwinQuarantineFile(_ *os.File) {}
