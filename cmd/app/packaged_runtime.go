// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/quardexus/multidex/internal/portableruntime"
)

type hostRuntimeLocation struct {
	Installation string
	PackageType  string
}

func resolveHostRuntimeLocation(executable string) (hostRuntimeLocation, error) {
	return resolveHostRuntimeLocationFor(executable, runtime.GOOS, os.UserConfigDir)
}

func resolveHostRuntimeLocationFor(executable, goos string, userConfigDir func() (string, error)) (hostRuntimeLocation, error) {
	absolute, err := filepath.Abs(executable)
	if err != nil {
		return hostRuntimeLocation{}, err
	}
	kind, err := desktopPackageType(absolute, goos)
	if err != nil {
		return hostRuntimeLocation{}, err
	}
	if kind == "" {
		return hostRuntimeLocation{Installation: filepath.Dir(absolute)}, nil
	}
	root, err := userConfigDir()
	if err != nil {
		return hostRuntimeLocation{}, fmt.Errorf("locate packaged application storage: %w", err)
	}
	if strings.TrimSpace(root) == "" || !filepath.IsAbs(root) {
		return hostRuntimeLocation{}, errors.New("packaged application storage requires an absolute user configuration directory")
	}
	return hostRuntimeLocation{Installation: filepath.Join(root, "Multidex"), PackageType: kind}, nil
}

func packageMetadata(file string, limit int64) ([]byte, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return nil, fmt.Errorf("invalid package metadata: %s", file)
	}
	stream, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	opened, err := stream.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("package metadata changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(stream, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("could not read bounded package metadata")
	}
	return data, nil
}

func desktopPackageType(executable, goos string) (string, error) {
	if goos != "darwin" && goos != "linux" {
		return "", nil
	}
	// Linux /usr/bin/multidex is a symlink into the immutable package payload.
	// Resolving it also makes tests of an extracted package match installation.
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return "", fmt.Errorf("resolve package executable: %w", err)
	}
	if filepath.Base(resolved) != "multidex-app" {
		return "", nil
	}
	directory := filepath.Dir(resolved)
	if goos == "linux" {
		// Keep an unrelated package.json beside a raw developer binary from
		// changing portable behavior. Extracted deb roots retain this suffix.
		if filepath.Base(directory) != "multidex" || filepath.Base(filepath.Dir(directory)) != "lib" || filepath.Base(filepath.Dir(filepath.Dir(directory))) != "usr" {
			return "", nil
		}
		data, err := packageMetadata(filepath.Join(directory, "package.json"), 4096)
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		var marker struct {
			Schema  string `json:"schema"`
			Product string `json:"product"`
			Type    string `json:"type"`
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&marker); err != nil {
			return "", fmt.Errorf("invalid desktop package marker: %w", err)
		}
		if decoder.Decode(&struct{}{}) != io.EOF || marker.Schema != "multidex-desktop-package-v1" || marker.Product != "multidex" || marker.Type != "deb" {
			return "", errors.New("unrecognized desktop package marker")
		}
		return "deb", nil
	}
	contents := filepath.Dir(directory)
	if filepath.Base(directory) != "MacOS" || filepath.Base(contents) != "Contents" || !strings.HasSuffix(filepath.Base(filepath.Dir(contents)), ".app") {
		return "", nil
	}
	data, err := packageMetadata(filepath.Join(contents, "Info.plist"), 64<<10)
	if err != nil {
		return "", fmt.Errorf("read application bundle identity: %w", err)
	}
	var plist struct {
		XMLName xml.Name `xml:"plist"`
		Dict    struct {
			Entries []struct {
				XMLName xml.Name
				Value   string `xml:",chardata"`
			} `xml:",any"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal(data, &plist); err != nil {
		return "", fmt.Errorf("invalid application bundle identity: %w", err)
	}
	want := map[string]string{"CFBundleIdentifier": "com.quardexus.multidex", "CFBundleExecutable": "multidex-app", "CFBundlePackageType": "APPL"}
	found := map[string]bool{}
	for i, item := range plist.Dict.Entries {
		value, required := want[item.Value]
		if item.XMLName.Local != "key" || !required {
			continue
		}
		if found[item.Value] || i+1 >= len(plist.Dict.Entries) || plist.Dict.Entries[i+1].XMLName.Local != "string" || plist.Dict.Entries[i+1].Value != value {
			return "", errors.New("unrecognized application bundle identity")
		}
		found[item.Value] = true
	}
	if len(found) != len(want) {
		return "", errors.New("application bundle identity is incomplete")
	}
	return "app", nil
}

func preparePackagedInstallation(location hostRuntimeLocation) error {
	if location.PackageType == "" {
		return nil
	}
	// The package never writes into /usr or its signed/read-only .app. Links
	// above the folder are followed only when the person or the system made
	// them (~/.config kept elsewhere, /home as a link).
	for current := filepath.Clean(location.Installation); ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err == nil && info.Mode()&os.ModeSymlink != 0 && current != filepath.Clean(location.Installation) && linkOfThisUser(info) {
			info, err = os.Stat(current)
		}
		if err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
			return fmt.Errorf("unsafe packaged storage ancestor: %s", current)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	if err := portableruntime.EnsureDirectory(location.Installation, 0700); err != nil {
		return err
	}
	return portableruntime.ProtectPrivateDirectoryRoot(location.Installation)
}

func packagedUpdateMessage(kind string) string {
	if kind == "" || kind == "app" || kind == "deb" {
		return ""
	}
	return "This installation is managed by its desktop package. Download and install the new version from https://multidex.cloud/#download."
}
