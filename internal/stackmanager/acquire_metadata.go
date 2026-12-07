// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

var acquireVersionPattern = regexp.MustCompile(`^(?:go|v)?[0-9]+(?:\.[0-9]+){0,3}(?:[+.-][A-Za-z0-9.]+)?$`)

func validateAcquireVersion(version string) error {
	if version != "" && (len(version) > 128 || !acquireVersionPattern.MatchString(version)) {
		return &Failure{Code: "invalid_version", Message: "Choose an exact published version, or omit it for the provider's current stable/LTS release."}
	}
	return nil
}
func acquireVersionCore(value string) string {
	value = strings.TrimPrefix(strings.TrimPrefix(value, "go"), "v")
	value, _, _ = strings.Cut(value, "+")
	return strings.TrimSuffix(value, "-LTS")
}
func acquireVersionMatches(expected, actual string) bool {
	return acquireVersionCore(expected) == acquireVersionCore(actual)
}
func newerAcquireVersion(a, b string) bool {
	aa, bb := strings.Split(acquireVersionCore(a), "."), strings.Split(acquireVersionCore(b), ".")
	for i := 0; i < len(aa) || i < len(bb); i++ {
		av, bv := 0, 0
		if i < len(aa) {
			av, _ = strconv.Atoi(aa[i])
		}
		if i < len(bb) {
			bv, _ = strconv.Atoi(bb[i])
		}
		if av != bv {
			return av > bv
		}
	}
	return a > b
}
func acquireMetadataIdentity(a acquisitionArtifact, value string, raw []byte) acquisitionArtifact {
	h := sha256.Sum256(raw)
	a.MetadataURL = value
	a.MetadataSHA256 = hex.EncodeToString(h[:])
	return a
}
func acquireFormat(value string) string {
	u, _ := url.Parse(value)
	if u != nil {
		value = u.Path
	}
	if strings.HasSuffix(value, ".zip") {
		return "zip"
	}
	if strings.HasSuffix(value, ".tar.gz") {
		return "tar.gz"
	}
	return ""
}
func (a *ManagedAcquirer) metadataJSON(ctx context.Context, value string, out any) ([]byte, error) {
	raw, err := a.metadata(ctx, value)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, &Failure{Code: "invalid_release", Message: "SDK release metadata is not valid JSON."}
	}
	return raw, nil
}
func acquireNotFound() error {
	return &Failure{Code: "release_unavailable", Message: "No verified archive for the exact requested version and host target is available. Choose a listed supported release or attach an existing environment."}
}
func (a *ManagedAcquirer) resolveArtifact(ctx context.Context, p Provider, version string) (acquisitionArtifact, error) {
	if !p.Builtin {
		return a.resolveCustom(ctx, p, version)
	}
	switch p.ID {
	case "multidex.go":
		return a.resolveGo(ctx, version)
	case "multidex.node":
		return a.resolveNode(ctx, version)
	case "multidex.python":
		return a.resolvePython(ctx, version)
	case "multidex.dotnet":
		return a.resolveDotnet(ctx, version)
	case "multidex.jvm":
		return a.resolveJVM(ctx, version)
	case "multidex.rust":
		return a.resolveRust(ctx, version)
	case "multidex.php":
		return a.resolvePHP(ctx, version)
	}
	return acquisitionArtifact{}, acquireNotFound()
}

func (a *ManagedAcquirer) resolveGo(ctx context.Context, version string) (acquisitionArtifact, error) {
	u := "https://go.dev/dl/?mode=json"
	if version != "" {
		u += "&include=all"
	}
	var releases []struct {
		Version string
		Stable  bool
		Files   []struct{ Filename, OS, Arch, SHA256, Kind string }
	}
	raw, err := a.metadataJSON(ctx, u, &releases)
	if err != nil {
		return acquisitionArtifact{}, err
	}
	for _, release := range releases {
		if version != "" && !acquireVersionMatches(version, release.Version) || version == "" && !release.Stable {
			continue
		}
		for _, file := range release.Files {
			if file.OS == a.host.OS && file.Arch == a.host.Arch && file.Kind == "archive" && path.Base(file.Filename) == file.Filename {
				return acquireMetadataIdentity(acquisitionArtifact{Version: acquireVersionCore(release.Version), URL: "https://go.dev/dl/" + file.Filename, Algorithm: "sha256", Hash: file.SHA256, Format: acquireFormat(file.Filename), Vendor: "Go project"}, u, raw), nil
			}
		}
	}
	return acquisitionArtifact{}, acquireNotFound()
}

func (a *ManagedAcquirer) resolveNode(ctx context.Context, version string) (acquisitionArtifact, error) {
	var releases []struct {
		Version string
		LTS     json.RawMessage
		Files   []string
	}
	_, err := a.metadataJSON(ctx, "https://nodejs.org/dist/index.json", &releases)
	if err != nil {
		return acquisitionArtifact{}, err
	}
	arch := a.host.Arch
	if arch == "amd64" {
		arch = "x64"
	}
	for _, release := range releases {
		if version != "" && !acquireVersionMatches(version, release.Version) || version == "" && (len(release.LTS) == 0 || string(release.LTS) == "false" || string(release.LTS) == "null") {
			continue
		}
		osName, extension := a.host.OS, ".tar.gz"
		if osName == "windows" {
			osName = "win"
			extension = ".zip"
		}
		filename := "node-" + release.Version + "-" + osName + "-" + arch + extension
		checksumURL := "https://nodejs.org/dist/" + release.Version + "/SHASUMS256.txt"
		raw, err := a.metadata(ctx, checksumURL)
		if err != nil {
			return acquisitionArtifact{}, err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == filename {
				return acquireMetadataIdentity(acquisitionArtifact{Version: acquireVersionCore(release.Version), URL: "https://nodejs.org/dist/" + release.Version + "/" + filename, Algorithm: "sha256", Hash: fields[0], Format: acquireFormat(filename), Vendor: "Node.js project"}, checksumURL, raw), nil
			}
		}
		return acquisitionArtifact{}, acquireNotFound()
	}
	return acquisitionArtifact{}, acquireNotFound()
}

type acquisitionGithubAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
}

func (a *ManagedAcquirer) resolvePython(ctx context.Context, version string) (acquisitionArtifact, error) {
	u := "https://api.github.com/repos/astral-sh/python-build-standalone/releases/latest"
	var release struct {
		Assets []acquisitionGithubAsset `json:"assets"`
	}
	raw, err := a.metadataJSON(ctx, u, &release)
	if err != nil {
		return acquisitionArtifact{}, err
	}
	triple := acquireRustTriple(a.host)
	if a.host.OS == "windows" {
		triple = strings.TrimSuffix(triple, "-msvc") + "-msvc"
	}
	pattern := regexp.MustCompile(`^cpython-([0-9]+\.[0-9]+\.[0-9]+)\+`)
	type candidate struct {
		asset   acquisitionGithubAsset
		version string
	}
	candidates := []candidate{}
	for _, asset := range release.Assets {
		match := pattern.FindStringSubmatch(asset.Name)
		if len(match) != 2 || !strings.Contains(asset.Name, "-"+triple+"-") || (!strings.HasSuffix(asset.Name, "-install_only.tar.gz") && !strings.HasSuffix(asset.Name, "-install_only_stripped.tar.gz")) {
			continue
		}
		if version != "" && !acquireVersionMatches(version, match[1]) {
			continue
		}
		candidates = append(candidates, candidate{asset, match[1]})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].version != candidates[j].version {
			return newerAcquireVersion(candidates[i].version, candidates[j].version)
		}
		return candidates[i].asset.Name > candidates[j].asset.Name
	})
	if len(candidates) == 0 {
		return acquisitionArtifact{}, acquireNotFound()
	}
	chosen := candidates[0]
	digest := strings.TrimPrefix(chosen.asset.Digest, "sha256:")
	if !sha256Pattern.MatchString(digest) {
		checksum, err := a.metadata(ctx, chosen.asset.URL+".sha256")
		if err != nil {
			return acquisitionArtifact{}, err
		}
		fields := strings.Fields(string(checksum))
		if len(fields) == 0 {
			return acquisitionArtifact{}, acquireNotFound()
		}
		digest = fields[0]
	}
	return acquireMetadataIdentity(acquisitionArtifact{Version: chosen.version, URL: chosen.asset.URL, Algorithm: "sha256", Hash: digest, Format: "tar.gz", Vendor: "Astral python-build-standalone (CPython distribution)"}, u, raw), nil
}

func (a *ManagedAcquirer) resolveDotnet(ctx context.Context, version string) (acquisitionArtifact, error) {
	channel, selected := "", version
	if version == "" {
		var index struct {
			Channels []struct {
				Version string `json:"channel-version"`
				SDK     string `json:"latest-sdk"`
				Type    string `json:"release-type"`
				Phase   string `json:"support-phase"`
			} `json:"releases-index"`
		}
		_, err := a.metadataJSON(ctx, "https://builds.dotnet.microsoft.com/dotnet/release-metadata/releases-index.json", &index)
		if err != nil {
			return acquisitionArtifact{}, err
		}
		for _, entry := range index.Channels {
			if entry.Type == "lts" && (entry.Phase == "active" || entry.Phase == "maintenance") && (channel == "" || newerAcquireVersion(entry.Version, channel)) {
				channel, selected = entry.Version, entry.SDK
			}
		}
	} else {
		parts := strings.Split(version, ".")
		if len(parts) < 3 {
			return acquisitionArtifact{}, acquireNotFound()
		}
		channel = strings.Join(parts[:2], ".")
	}
	if channel == "" {
		return acquisitionArtifact{}, acquireNotFound()
	}
	u := "https://builds.dotnet.microsoft.com/dotnet/release-metadata/" + channel + "/releases.json"
	type sdk struct {
		Version string
		Files   []struct {
			RID  string `json:"rid"`
			URL  string `json:"url"`
			Hash string `json:"hash"`
		}
	}
	var releases struct {
		Releases []struct {
			SDK  sdk   `json:"sdk"`
			SDKs []sdk `json:"sdks"`
		} `json:"releases"`
	}
	raw, err := a.metadataJSON(ctx, u, &releases)
	if err != nil {
		return acquisitionArtifact{}, err
	}
	osName := a.host.OS
	if osName == "windows" {
		osName = "win"
	}
	if osName == "darwin" {
		osName = "osx"
	}
	arch := a.host.Arch
	if arch == "amd64" {
		arch = "x64"
	}
	rid := osName + "-" + arch
	for _, release := range releases.Releases {
		for _, sdk := range append(release.SDKs, release.SDK) {
			if sdk.Version != selected {
				continue
			}
			for _, file := range sdk.Files {
				format := acquireFormat(file.URL)
				if file.RID == rid && format != "" {
					return acquireMetadataIdentity(acquisitionArtifact{Version: sdk.Version, URL: file.URL, Algorithm: "sha512", Hash: file.Hash, Format: format, Vendor: "Microsoft .NET"}, u, raw), nil
				}
			}
		}
	}
	return acquisitionArtifact{}, acquireNotFound()
}

func (a *ManagedAcquirer) resolveJVM(ctx context.Context, version string) (acquisitionArtifact, error) {
	major := 0
	if version == "" {
		var info struct {
			LatestLTS int `json:"most_recent_lts"`
		}
		if _, err := a.metadataJSON(ctx, "https://api.adoptium.net/v3/info/available_releases", &info); err != nil {
			return acquisitionArtifact{}, err
		}
		major = info.LatestLTS
	} else {
		major, _ = strconv.Atoi(strings.Split(version, ".")[0])
	}
	if major < 8 {
		return acquisitionArtifact{}, acquireNotFound()
	}
	osName := a.host.OS
	if osName == "darwin" {
		osName = "mac"
	}
	arch := a.host.Arch
	if arch == "amd64" {
		arch = "x64"
	}
	if arch == "arm64" {
		arch = "aarch64"
	}
	// Request small bounded pages: Adoptium sends Cache-Control: no-transform so
	// large uncompressed pages (>16 KiB) can stall on networks that throttle large
	// Cloudflare responses, while page_size=2 stays ~5-7 KiB per page.
	const pageSize = 2
	maxPages := 1
	if version != "" {
		maxPages = 25
	}
	var lastDigest [32]byte
	for page := 0; page < maxPages; page++ {
		u := fmt.Sprintf("https://api.adoptium.net/v3/assets/feature_releases/%d/ga?architecture=%s&image_type=jdk&os=%s&vendor=eclipse&page=%d&page_size=%d&sort_order=DESC", major, arch, osName, page, pageSize)
		var releases []struct {
			Version struct {
				OpenJDK string `json:"openjdk_version"`
				Semver  string `json:"semver"`
			} `json:"version_data"`
			Binaries []struct {
				Package struct{ Link, Checksum string } `json:"package"`
			} `json:"binaries"`
		}
		raw, err := a.metadataJSON(ctx, u, &releases)
		if err != nil {
			var fail *Failure
			if errors.As(err, &fail) && fail.Code == "download_unavailable" && strings.Contains(fail.Message, "HTTP 404") {
				return acquisitionArtifact{}, acquireNotFound()
			}
			return acquisitionArtifact{}, err
		}
		for _, release := range releases {
			selected := strings.TrimSuffix(release.Version.OpenJDK, "-LTS")
			if selected == "" {
				selected = release.Version.Semver
			}
			if version != "" {
				if strings.Contains(version, "+") {
					if version != selected && version != release.Version.Semver {
						continue
					}
				} else if !acquireVersionMatches(version, selected) {
					continue
				}
			}
			for _, binary := range release.Binaries {
				format := acquireFormat(binary.Package.Link)
				if format != "" {
					return acquireMetadataIdentity(acquisitionArtifact{Version: selected, URL: binary.Package.Link, Algorithm: "sha256", Hash: binary.Package.Checksum, Format: format, Vendor: "Eclipse Adoptium Temurin"}, u, raw), nil
				}
			}
		}
		pageDigest := sha256.Sum256(raw)
		if len(releases) < pageSize || page > 0 && pageDigest == lastDigest {
			break
		}
		lastDigest = pageDigest
	}
	return acquisitionArtifact{}, acquireNotFound()
}

func acquireRustTriple(host Target) string {
	arch := host.Arch
	if arch == "amd64" {
		arch = "x86_64"
	}
	if arch == "arm64" {
		arch = "aarch64"
	}
	switch host.OS {
	case "windows":
		return arch + "-pc-windows-msvc"
	case "darwin":
		return arch + "-apple-darwin"
	default:
		return arch + "-unknown-linux-gnu"
	}
}
func (a *ManagedAcquirer) resolveRust(ctx context.Context, version string) (acquisitionArtifact, error) {
	channel := version
	if channel == "" {
		channel = "stable"
	}
	u := "https://static.rust-lang.org/dist/channel-rust-" + channel + ".toml"
	raw, err := a.metadata(ctx, u)
	if err != nil {
		return acquisitionArtifact{}, err
	}
	var manifest struct {
		Packages map[string]struct {
			Version string `toml:"version"`
			Targets map[string]struct {
				Available bool   `toml:"available"`
				URL       string `toml:"url"`
				Hash      string `toml:"hash"`
			} `toml:"target"`
		} `toml:"pkg"`
	}
	if err := toml.Unmarshal(raw, &manifest); err != nil {
		return acquisitionArtifact{}, &Failure{Code: "invalid_release", Message: "Rust distribution metadata is malformed."}
	}
	rust, ok := manifest.Packages["rust"]
	if !ok {
		return acquisitionArtifact{}, acquireNotFound()
	}
	selected := strings.Fields(rust.Version)
	if len(selected) == 0 || version != "" && !acquireVersionMatches(version, selected[0]) {
		return acquisitionArtifact{}, acquireNotFound()
	}
	triple := acquireRustTriple(a.host)
	target, ok := rust.Targets[triple]
	if !ok || !target.Available {
		return acquisitionArtifact{}, acquireNotFound()
	}
	return acquireMetadataIdentity(acquisitionArtifact{Version: selected[0], URL: target.URL, Algorithm: "sha256", Hash: target.Hash, Format: acquireFormat(target.URL), Vendor: "Rust project", RustTarget: triple}, u, raw), nil
}

func (a *ManagedAcquirer) resolvePHP(ctx context.Context, version string) (acquisitionArtifact, error) {
	u := "https://windows.php.net/downloads/releases/releases.json"
	var releases map[string]map[string]json.RawMessage
	raw, err := a.metadataJSON(ctx, u, &releases)
	if err != nil {
		return acquisitionArtifact{}, err
	}
	type candidate struct{ version, name, digest string }
	var choices []candidate
	for _, release := range releases {
		var selected string
		_ = json.Unmarshal(release["version"], &selected)
		if selected == "" || version != "" && !acquireVersionMatches(version, selected) {
			continue
		}
		for name, value := range release {
			if !strings.HasPrefix(name, "nts-") || !strings.HasSuffix(name, "-x64") {
				continue
			}
			var binary struct{ Zip struct{ Path, SHA256 string } }
			if json.Unmarshal(value, &binary) != nil || path.Base(binary.Zip.Path) != binary.Zip.Path || !strings.HasSuffix(binary.Zip.Path, ".zip") {
				continue
			}
			choices = append(choices, candidate{selected, binary.Zip.Path, binary.Zip.SHA256})
		}
	}
	sort.Slice(choices, func(i, j int) bool {
		if choices[i].version != choices[j].version {
			return newerAcquireVersion(choices[i].version, choices[j].version)
		}
		return choices[i].name > choices[j].name
	})
	if len(choices) == 0 {
		return acquisitionArtifact{}, acquireNotFound()
	}
	selected := choices[0]
	return acquireMetadataIdentity(acquisitionArtifact{Version: selected.version, URL: "https://windows.php.net/downloads/releases/" + selected.name, Algorithm: "sha256", Hash: selected.digest, Format: "zip", Vendor: "PHP project"}, u, raw), nil
}

func metadataDecodeStrict(raw []byte, dst any) error {
	if err := acquisitionUniqueJSON(raw); err != nil {
		return err
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("expected exactly one adapter result")
	}
	return nil
}

func acquisitionUniqueJSON(raw []byte) error {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	var value func(int) error
	value = func(depth int) error {
		if depth > 64 {
			return errors.New("adapter result nesting exceeds its bound")
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delimiter, compound := token.(json.Delim)
		if !compound {
			return nil
		}
		switch delimiter {
		case '{':
			keys := map[string]bool{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || keys[name] {
					return errors.New("adapter result contains duplicate keys")
				}
				keys[name] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("invalid adapter result delimiter")
		}
		_, err = decoder.Token()
		return err
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("adapter result must contain one JSON value")
	}
	return nil
}
