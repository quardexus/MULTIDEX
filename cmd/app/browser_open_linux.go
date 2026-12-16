// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

var errNoGraphicalSession = errors.New("no graphical session (DISPLAY/WAYLAND_DISPLAY unset)")

func openURLInDefaultBrowser(targetURL string) error {
	validated, err := validateBrowserFallbackURL(targetURL)
	if err != nil {
		return err
	}
	if strings.TrimSpace(os.Getenv("DISPLAY")) == "" && strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == "" {
		return errNoGraphicalSession
	}
	opener, err := exec.LookPath("xdg-open")
	if err != nil {
		return fmt.Errorf("locate xdg-open: %w", err)
	}
	cmd := exec.Command(opener, validated)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch xdg-open: %w", err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
