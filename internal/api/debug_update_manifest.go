// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/quardexus/multidex/internal/selfupdate"
)

var debugUpdateVersionSegmentRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
var debugUpdateSHA256RE = regexp.MustCompile(`^[a-f0-9]{64}$`)

// fetchHostUpdateManifest mirrors the GUI's artifact selection for the host's
// installation type. It forwards the exact sidecar bytes; runHostUpdater remains
// the authority for Ed25519 signature, version and downloaded-payload checks.
func fetchHostUpdateManifest(ctx context.Context, product, platform, localVersion, packageKind string) (*selfupdate.Manifest, []byte, error) {
	extension := map[string]string{"app": ".dmg", "deb": ".deb"}[packageKind]
	if packageKind != "" && extension == "" {
		return nil, nil, errors.New("this installation is managed by an unsupported desktop package")
	}
	if packageKind == "app" && (product != "multidex" || platform != "darwin-arm64" && platform != "darwin-amd64") {
		return nil, nil, errors.New("application bundle updates require a supported Multidex macOS platform")
	}
	if packageKind == "deb" && (product != "multidex" || platform != "linux-amd64" && platform != "linux-arm64") {
		return nil, nil, errors.New("Debian package updates require a supported Multidex Linux platform")
	}
	manifest, raw, err := fetchUpdateManifest(ctx, product, platform, localVersion)
	if err != nil || manifest == nil || packageKind == "" {
		return manifest, raw, err
	}
	if manifest.Product != product || manifest.Platform != platform || len(manifest.Version) > 128 || manifest.Version == "." || manifest.Version == ".." || !debugUpdateVersionSegmentRE.MatchString(manifest.Version) {
		return nil, nil, errors.New("update channel does not identify the expected installer release")
	}
	filename := "multidex-app_" + manifest.Version + "_" + strings.Replace(platform, "-", "_", 1) + extension
	url := "https://" + selfupdate.TrustedHost + "/" + product + "/download/" + manifest.Version + "/" + filename
	selected, selectedRaw, err := fetchUpdateManifestAt(ctx, url+".update.json", false)
	if err != nil {
		return nil, nil, fmt.Errorf("check installer metadata: %w", err)
	}
	if selected == nil || selected.Product != product || selected.Platform != platform || selected.Version != manifest.Version || selected.Filename != filename || selected.URL != url ||
		selected.SignatureVersion != selfupdate.SignatureVersion || selected.Signature == "" || selected.Size <= 0 || !debugUpdateSHA256RE.MatchString(selected.SHA256) {
		return nil, nil, errors.New("installer metadata does not match the selected release")
	}
	return selected, selectedRaw, nil
}
