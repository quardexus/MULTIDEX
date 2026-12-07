// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
//go:build windows

package stackmanager

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// Resolve by an opened handle: EvalSymlinks can fail for Windows directory
// junctions used by SDK managers. Never pin the bytes of a launcher shim.
func canonicalExistingPath(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buffer := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buffer[0], uint32(len(buffer)), 0)
	if err != nil {
		return "", err
	}
	if n == 0 || n >= uint32(len(buffer)) {
		return "", fmt.Errorf("invalid resolved SDK path")
	}
	real := windows.UTF16ToString(buffer[:n])
	if strings.HasPrefix(real, `\\?\UNC\`) {
		real = `\\` + strings.TrimPrefix(real, `\\?\UNC\`)
	} else {
		real = strings.TrimPrefix(real, `\\?\`)
	}
	if !filepath.IsAbs(real) {
		return "", fmt.Errorf("SDK path is not absolute")
	}
	return filepath.Clean(real), nil
}

func canonicalToolExecutable(path string) (string, error) {
	seen := map[string]bool{}
	for depth := 0; depth < 8; depth++ {
		key := strings.ToLower(filepath.Clean(path))
		if seen[key] {
			return "", fmt.Errorf("SDK shim cycle")
		}
		seen[key] = true
		if !strings.EqualFold(filepath.Base(filepath.Dir(path)), "shims") || !strings.EqualFold(filepath.Ext(path), ".exe") {
			return canonicalExistingPath(path)
		}
		shim := strings.TrimSuffix(path, filepath.Ext(path)) + ".shim"
		f, err := os.Open(shim)
		if os.IsNotExist(err) {
			return canonicalExistingPath(path)
		}
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(io.LimitReader(f, 16<<10+1))
		f.Close()
		if err != nil {
			return "", err
		}
		if len(data) > 16<<10 {
			return "", fmt.Errorf("SDK shim metadata is too large")
		}
		path, err = scoopShimTarget(string(data))
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("SDK shim chain is too deep")
}

func scoopShimTarget(text string) (string, error) {
	var target string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimPrefix(text, "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || seen[key] || len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
			return "", fmt.Errorf("unsupported SDK shim metadata")
		}
		seen[key] = true
		value = value[1 : len(value)-1]
		if strings.ContainsAny(value, "\"\x00\r\n") {
			return "", fmt.Errorf("invalid SDK shim target")
		}
		switch key {
		case "path":
			target = value
		case "args":
			if value != "" {
				return "", fmt.Errorf("SDK shims with arguments require selecting the executable directly")
			}
		default:
			return "", fmt.Errorf("unsupported SDK shim field")
		}
	}
	if !filepath.IsAbs(target) || !strings.EqualFold(filepath.Ext(target), ".exe") {
		return "", fmt.Errorf("SDK shim must identify an absolute executable")
	}
	return target, nil
}
