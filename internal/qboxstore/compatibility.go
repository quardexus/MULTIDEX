// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package qboxstore

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/qdex"
)

const MaxCatalogFormats = 16
const MaxCatalogFeatures = 64

var catalogFormatRE = regexp.MustCompile(`^[1-9][0-9]{0,3}\.[0-9]{1,4}$`)
var catalogFeatureRE = regexp.MustCompile(`^[a-z][a-z0-9]*(?:[._-][a-z0-9]+)*$`)

// Compatibility is the catalog envelope, not a runtime launch specification.
type Compatibility struct {
	Targets          []string `json:"targets,omitempty"`
	MinHostVersion   string   `json:"min_host_version,omitempty"`
	RequiredFeatures []string `json:"required_features,omitempty"`
}

func (c *Compatibility) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return fmt.Errorf("compatibility must be an object")
	}
	var value Compatibility
	for key, rawValue := range fields {
		switch key {
		case "targets":
			if err := json.Unmarshal(rawValue, &value.Targets); err != nil || value.Targets == nil || len(value.Targets) == 0 {
				return fmt.Errorf("compatibility targets must be a nonempty array")
			}
		case "min_host_version":
			if err := json.Unmarshal(rawValue, &value.MinHostVersion); err != nil || !qdex.ValidDependencyVersion(value.MinHostVersion) {
				return fmt.Errorf("min_host_version must be strict SemVer")
			}
		case "required_features":
			if err := json.Unmarshal(rawValue, &value.RequiredFeatures); err != nil || value.RequiredFeatures == nil || len(value.RequiredFeatures) == 0 {
				return fmt.Errorf("required_features must be a nonempty array")
			}
		default:
			return fmt.Errorf("unknown compatibility field %q", key)
		}
	}
	if err := validateTokens(value.Targets, 10, validCatalogTarget, "targets"); err != nil {
		return err
	}
	if err := validateTokens(value.RequiredFeatures, MaxCatalogFeatures, validCatalogFeature, "required_features"); err != nil {
		return err
	}
	sort.Strings(value.Targets)
	sort.Strings(value.RequiredFeatures)
	*c = value
	return nil
}

func validCatalogTarget(value string) bool {
	return qdex.ValidTarget(value)
}

func validCatalogFeature(value string) bool {
	return len(value) <= 128 && catalogFeatureRE.MatchString(value)
}

func validateTokens(values []string, limit int, valid func(string) bool, field string) error {
	if len(values) > limit {
		return fmt.Errorf("%s exceeds limit %d", field, limit)
	}
	seen := map[string]bool{}
	for _, value := range values {
		if !valid(value) || seen[value] {
			return fmt.Errorf("invalid or duplicate %s value %q", field, value)
		}
		seen[value] = true
	}
	return nil
}

// ClientCapabilities is also the signed selection context. Negotiated is local
// bookkeeping: default clients keep the existing response envelope.
type ClientCapabilities struct {
	View                 string   `json:"view"`
	Formats              []string `json:"qbox_formats"`
	Target               string   `json:"target,omitempty"`
	HostVersion          string   `json:"host_version,omitempty"`
	Features             []string `json:"features"`
	Channel              string   `json:"channel,omitempty"`
	Negotiated           bool     `json:"-"`
	ExplicitCapabilities bool     `json:"-"`
}

func DefaultClientCapabilities() ClientCapabilities {
	return ClientCapabilities{View: "legacy", Formats: []string{"1.0"}, Features: []string{}}
}

// ParseClientCapabilities never turns a malformed/empty constraint into an
// unrestricted request. Unknown well-formed formats simply match no envelope.
func ParseClientCapabilities(query url.Values) (ClientCapabilities, error) {
	c := DefaultClientCapabilities()
	for key := range query {
		for _, known := range []string{"qbox_formats", "target", "host_version", "features", "channel"} {
			if strings.HasPrefix(key, known+"[") {
				return c, fmt.Errorf("%s must be a scalar query parameter", known)
			}
		}
	}
	for _, key := range []string{"qbox_formats", "target", "host_version", "features", "channel"} {
		values, present := query[key]
		if !present {
			continue
		}
		if len(values) != 1 || values[0] == "" {
			return c, fmt.Errorf("%s must occur once and be nonempty", key)
		}
		c.Negotiated = true
		if key != "channel" {
			c.ExplicitCapabilities = true
			c.View = "capabilities"
		}
		value := values[0]
		switch key {
		case "qbox_formats":
			c.Formats = strings.Split(value, ",")
			if err := validateTokens(c.Formats, MaxCatalogFormats, catalogFormatRE.MatchString, key); err != nil {
				return c, err
			}
			sort.Strings(c.Formats)
		case "target":
			if !validCatalogTarget(value) {
				return c, fmt.Errorf("invalid target")
			}
			c.Target = value
		case "host_version":
			if !qdex.ValidDependencyVersion(value) {
				return c, fmt.Errorf("host_version must be strict SemVer")
			}
			c.HostVersion = value
		case "features":
			c.Features = strings.Split(value, ",")
			if err := validateTokens(c.Features, MaxCatalogFeatures, validCatalogFeature, key); err != nil {
				return c, err
			}
			sort.Strings(c.Features)
		case "channel":
			if !ValidChannel(value) {
				return c, fmt.Errorf("invalid channel")
			}
			c.Channel = value
		}
	}
	return c, nil
}

func effectiveCatalogFormat(version string) string {
	if version == "" {
		return "1.0"
	}
	return version
}

func (c ClientCapabilities) Matches(m *Manifest) bool {
	if m == nil {
		return false
	}
	format := effectiveCatalogFormat(m.FormatVersion)
	if (format != "1.0" && format != "2.0") || !contains(c.Formats, format) {
		return false
	}
	if requirements := m.Compatibility; requirements != nil {
		if requirements.MinHostVersion != "" && !qdex.SatisfiesMinimum(c.HostVersion, requirements.MinHostVersion) {
			return false
		}
		for _, feature := range requirements.RequiredFeatures {
			if !contains(c.Features, feature) {
				return false
			}
		}
	}
	if c.Target == "" {
		return true
	}
	if qdex.ContainerTarget(c.Target) {
		if format != "2.0" || m.Admission == nil {
			return false
		}
		found := false
		for _, launch := range m.Admission.Launches {
			found = found || launch.Target == c.Target && launch.Container != nil
		}
		if !found {
			return false
		}
	}
	osName := qdex.TargetOS(c.Target)
	if len(m.Platforms) > 0 && !contains(m.Platforms, osName) {
		return false
	}
	if m.Compatibility != nil && len(m.Compatibility.Targets) > 0 {
		return contains(m.Compatibility.Targets, c.Target)
	}
	// Static Web is served by the host. OS-only executable declarations prove
	// no CPU architecture; a process command is not a portability proof either.
	return m.Index != "" && len(m.Executable) == 0 && m.Command == ""
}

func filterCompatible(releases []Release, c ClientCapabilities) []Release {
	result := make([]Release, 0, len(releases))
	for _, release := range releases {
		if c.Matches(release.manifest) {
			result = append(result, release)
		}
	}
	return result
}

func (c ClientCapabilities) scanChannel() string {
	if c.ExplicitCapabilities {
		return c.Channel
	}
	// Legacy clients fetch an unfiltered snapshot even when requesting a
	// channel-specific catalog. Choose its attested digest before filtering.
	return ""
}

func selectCompatible(releases []Release, c ClientCapabilities) []Release {
	releases = filterCompatible(releases, c)
	if c.ExplicitCapabilities && c.Channel != "" {
		return releases
	}
	canonical := make(map[string]string, len(releases))
	result := make([]Release, 0, len(releases))
	for _, release := range releases {
		if _, exists := canonical[release.Version]; !exists {
			canonical[release.Version] = release.Sha256
			if c.Channel == "" {
				result = append(result, release)
			}
		}
	}
	if c.Channel != "" {
		for _, release := range releases {
			if release.Channel == c.Channel && release.Sha256 == canonical[release.Version] {
				result = append(result, release)
			}
		}
	}
	return result
}

func (s *Store) CompatibleReleases(name string, publicOnly bool, baseURL string, c ClientCapabilities) ([]Release, error) {
	if c.Channel != "" && !ValidChannel(c.Channel) {
		return nil, fmt.Errorf("invalid channel")
	}
	releases, err := s.ListReleases(name, publicOnly, baseURL, c.scanChannel())
	if err != nil {
		return nil, err
	}
	return selectCompatible(releases, c), nil
}

func (s *Store) CompatibleProducts(publicOnly bool, c ClientCapabilities) ([]Product, error) {
	scan := s.listReleasesInternal
	if publicOnly {
		scan = s.listPublicReleasesInternal
	}
	catalog, err := s.compatibleInventory(publicOnly, c, scan)
	if err != nil {
		return nil, err
	}
	result := make([]Product, 0, len(catalog))
	for _, product := range catalog {
		result = append(result, product.Product)
	}
	return result, nil
}

// One response scans each visible product exactly once: product summaries and P2P release details agree.
func (s *Store) compatibleInventory(publicOnly bool, c ClientCapabilities, scan func(string, string, string) ([]Release, error)) ([]CatalogProduct, error) {
	if c.Channel != "" && !ValidChannel(c.Channel) {
		return nil, fmt.Errorf("invalid channel")
	}
	md, err := s.loadMetadata()
	if err != nil {
		return nil, err
	}
	names, err := s.productNames()
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	result := make([]CatalogProduct, 0, len(names))
	var unreadable error
	for _, name := range names {
		app := md.Apps[name]
		if publicOnly && !app.Shared {
			continue
		}
		releases, err := scan(name, c.scanChannel(), "")
		if err != nil {
			log.Printf("package store: %s is left out: %v", name, err)
			unreadable = err
			continue
		}
		scanned := releases
		releases = selectCompatible(scanned, c)
		if len(releases) == 0 {
			continue
		}
		selected := s.productFromManifest(*releases[0].manifest, app, true)
		channels := map[string]bool{}
		selectedDigests := make(map[string]string, len(releases))
		for _, release := range releases {
			selectedDigests[release.Version] = release.Sha256
		}
		for _, release := range scanned {
			if (c.Channel == "" || release.Channel == c.Channel) && c.Matches(release.manifest) && selectedDigests[release.Version] == release.Sha256 {
				channels[release.Channel] = true
			}
		}
		for channel := range channels {
			selected.Channels = append(selected.Channels, channel)
		}
		sort.Strings(selected.Channels)
		result = append(result, CatalogProduct{Product: *selected, Releases: releases})
	}
	if len(result) == 0 && unreadable != nil {
		return nil, unreadable // a broken disk must not look like an empty store
	}
	return result, nil
}

func (s *Store) CheckCompatibleUpdate(name, currentVersion, baseURL string, publicOnly bool, c ClientCapabilities) (*UpdateInfo, error) {
	if !validName(name) || !validVersion(currentVersion) {
		return nil, fmt.Errorf("invalid update identity/version")
	}
	if c.Channel == "" {
		c.Channel = ChannelStable
	}
	releases, err := s.CompatibleReleases(name, publicOnly, baseURL, c)
	if err != nil {
		return nil, err
	}
	if len(releases) == 0 || compareVersions(currentVersion, releases[0].Version) >= 0 {
		return nil, nil
	}
	latest := releases[0]
	return &UpdateInfo{Product: name, Version: latest.Version, Channel: latest.Channel,
		Filename: latest.Filename, DownloadURL: latest.DownloadURL, Size: latest.Size,
		Sha256: latest.Sha256, Notes: latest.Notes, FormatVersion: latest.FormatVersion,
		Compatibility: latest.Compatibility, Source: latest.Source, Platforms: latest.Platforms, Runtime: latest.Runtime,
		Dependencies: latest.Dependencies, Requirements: latest.Requirements, Admission: latest.Admission, BasedOn: latest.BasedOn}, nil
}
