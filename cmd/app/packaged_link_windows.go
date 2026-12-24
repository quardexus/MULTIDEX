// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import "os"

// No desktop package on Windows keeps its data in a shared place.
func linkOfThisUser(os.FileInfo) bool { return false }
