// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build darwin

package main

import (
	"fmt"
	"os/exec"
)

func openURLInDefaultBrowser(targetURL string) error {
	validated, err := validateBrowserFallbackURL(targetURL)
	if err != nil {
		return err
	}
	cmd := exec.Command("/usr/bin/open", validated)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("open default browser: %w", err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
