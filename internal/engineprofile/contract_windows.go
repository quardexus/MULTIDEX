// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build windows

package engineprofile

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// FinalizeHostArgs appends the validated profile to an already constructed
// production child command. The dedicated argv is the native WebView creation
// authority; environment variables are retained only as defense in depth.
func FinalizeHostArgs(args []string, profile string) ([]string, error) {
	clean, err := ValidateUserDataFolder(profile)
	if err != nil {
		return nil, err
	}
	if len(args) < 3 || args[1] != HostFlag {
		return nil, errors.New("built-in engine command has an invalid host prefix")
	}
	for _, arg := range args[3:] {
		if arg == UserDataFolderFlag {
			return nil, errors.New("built-in engine command already contains a WebView2 profile")
		}
	}
	return append(args, UserDataFolderFlag, clean), nil
}

// ParseHostArgs recognizes and validates the private child-process command.
func ParseHostArgs(args []string) (url, profile string, handled bool, err error) {
	if len(args) == 0 || args[0] != HostFlag {
		return "", "", false, nil
	}
	if len(args) != 4 || args[2] != UserDataFolderFlag || strings.TrimSpace(args[1]) == "" {
		return "", "", true, fmt.Errorf(
			"%s requires URL followed by %s and one absolute local path",
			HostFlag, UserDataFolderFlag,
		)
	}
	clean, validateErr := ValidateUserDataFolder(args[3])
	if validateErr != nil {
		return "", "", true, validateErr
	}
	return args[1], clean, true, nil
}

// ValidateUserDataFolder rejects ambiguous, root and network-backed paths.
func ValidateUserDataFolder(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return "", errors.New("built-in engine WebView2 profile must be non-empty and absolute")
	}
	clean := filepath.Clean(path)
	lower := strings.ToLower(clean)
	if strings.HasPrefix(lower, `\\?\unc\`) || (strings.HasPrefix(clean, `\\`) && !strings.HasPrefix(clean, `\\?\`)) {
		return "", errors.New("built-in engine WebView2 profile cannot use a network path")
	}
	volume := filepath.VolumeName(clean)
	if volume == "" {
		return "", errors.New("built-in engine WebView2 profile has no local volume")
	}
	root := filepath.Clean(volume + `\`)
	if strings.EqualFold(clean, root) {
		return "", errors.New("built-in engine WebView2 profile cannot use a volume root")
	}
	rootPtr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return "", fmt.Errorf("inspect built-in engine profile volume: %w", err)
	}
	switch windows.GetDriveType(rootPtr) {
	case windows.DRIVE_REMOTE:
		return "", errors.New("built-in engine WebView2 profile cannot use a network volume")
	case windows.DRIVE_UNKNOWN, windows.DRIVE_NO_ROOT_DIR:
		return "", errors.New("built-in engine WebView2 profile volume is unavailable")
	}
	return clean, nil
}

// ProfileOwned probes WebView2's existing lockfile without creating, deleting,
// or opening any profile payload. An exclusive open succeeds only when no
// browser process owns the profile. Callers must treat any non-ownership error
// as unknown and must not inspect or join that profile.
func ProfileOwned(profile string) (bool, error) {
	clean, err := ValidateUserDataFolder(profile)
	if err != nil {
		return false, err
	}
	name, err := windows.UTF16PtrFromString(filepath.Join(clean, "EBWebView", "lockfile"))
	if err != nil {
		return false, err
	}
	handle, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err == nil {
		_ = windows.CloseHandle(handle)
		return false, nil
	}
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return false, nil
	}
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return true, nil
	}
	return false, err
}
