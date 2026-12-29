// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package config

// AppVersion is the Multidex shell release. A release build sets it with
// -ldflags "-X github.com/quardexus/multidex/internal/config.AppVersion=x.y.z",
// so release builds never rewrite this tracked file. It must stay a string
// variable: -X silently ignores a constant. This value is the default for
// source builds, including release archives without a .git directory.
var AppVersion = "0.8.18"
