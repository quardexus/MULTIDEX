// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows && !darwin && !linux

package main

import "errors"

func openURLInDefaultBrowser(targetURL string) error {
	if _, err := validateBrowserFallbackURL(targetURL); err != nil {
		return err
	}
	return errors.New("default browser launch is not supported on this platform")
}
