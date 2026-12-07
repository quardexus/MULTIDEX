//go:build single

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import _ "embed"

//go:embed resource/module.bin
var embeddedModule []byte
