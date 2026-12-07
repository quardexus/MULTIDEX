//go:build !windows

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package installer

// removalMayClear is false: an open file does not block its removal here.
func removalMayClear(error) bool { return false }
