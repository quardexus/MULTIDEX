// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows && !linux && !darwin

package main

import (
	"errors"
	"os/exec"
	"time"
)

// Release tooling rejects platforms outside Windows, Linux and Darwin. Keep
// this build fallback fail-closed as well: without a stable native process
// identity, rollback must never overwrite a possibly running replacement.
func trackUpdateProcessTree(_ *exec.Cmd, _ string, _ time.Time) bool { return false }

func releaseUpdateProcessTree(_ *exec.Cmd) {}

func terminateUpdateProcess(_ *exec.Cmd, _ <-chan error, _ time.Duration) error {
	return errors.New("stable replacement process identity is unsupported on this platform")
}
