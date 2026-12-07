// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows && !darwin

package api

import "os/exec"

func openExternalBrowserURL(targetURL string) error {
	if _, err := parseHTTPURL(targetURL); err != nil {
		return err
	}
	cmd := exec.Command("xdg-open", targetURL)
	return cmd.Start()
}
