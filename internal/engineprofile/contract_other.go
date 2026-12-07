// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

package engineprofile

import (
	"errors"
	"strings"
)

func FinalizeHostArgs(args []string, _ string) ([]string, error) { return args, nil }

func ParseHostArgs(args []string) (url, profile string, handled bool, err error) {
	if len(args) == 0 || args[0] != HostFlag {
		return "", "", false, nil
	}
	if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
		return "", "", true, errors.New("built-in engine host requires exactly one URL")
	}
	return args[1], "", true, nil
}

func ProfileOwned(string) (bool, error) { return false, nil }
