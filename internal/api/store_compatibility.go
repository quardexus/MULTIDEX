// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/config"
	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/qdex"
	"github.com/quardexus/multidex/internal/qsign"
)

type storeHostCompatibility struct {
	Status        string `json:"status"`
	ReasonCode    string `json:"reason_code"`
	Message       string `json:"message"`
	Target        string `json:"target"`
	PackageSHA256 string `json:"package_sha256"`
}
type storeRuntimeRequirement struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Version  string `json:"version,omitempty"`
	Required bool   `json:"required"`
	State    string `json:"state"`
}
type storeSourceView struct {
	*qdex.SourceAvailability
	Status string `json:"status"`
}
type storeReleaseView struct {
	qboxstore.Release
	HostCompatibility   storeHostCompatibility    `json:"host_compatibility"`
	RuntimeRequirements []storeRuntimeRequirement `json:"runtime_requirements"`
	Source              storeSourceView           `json:"source"`
}

type storeProductView struct {
	qboxstore.Product
	Releases []storeReleaseView `json:"releases"`
}

func latestStoreCandidate(releases []storeReleaseView) []storeReleaseView {
	if len(releases) == 0 {
		return releases
	}
	for _, release := range releases {
		if release.HostCompatibility.Status == "compatible" || release.HostCompatibility.Status == "preparation_required" {
			return []storeReleaseView{release}
		}
	}
	for _, release := range releases {
		if release.HostCompatibility.Status == "unknown" {
			return []storeReleaseView{release}
		}
	}
	return releases[:1]
}

// Browsing deliberately does not filter by target: OS-only legacy native
// packages must remain visible as unknown, rather than silently disappearing.
func storeCapabilityQuery(channel string, exactTarget bool) url.Values {
	q := url.Values{"qbox_formats": {"1.0,2.0"}, "host_version": {config.AppVersion}}
	if channel != "" {
		q.Set("channel", channel)
	}
	if exactTarget {
		q.Set("target", runtime.GOOS+"-"+runtime.GOARCH)
	}
	return q
}

func checkStoreSelection(query url.Values, actual *qboxstore.ClientCapabilities) error {
	if actual == nil {
		return nil
	} // old server: exact digest check still applies
	expected, err := qboxstore.ParseClientCapabilities(query)
	if err != nil {
		return err
	}
	a, _ := json.Marshal(expected)
	b, _ := json.Marshal(actual)
	if string(a) != string(b) {
		return fmt.Errorf("signed catalog selection differs from requested capabilities")
	}
	return nil
}

func selectionDownloadURL(raw string, browse url.Values, exactTarget bool) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	if q.Get("channel") == "" && browse.Get("channel") != "" {
		q.Set("channel", browse.Get("channel"))
	}
	for key, values := range browse {
		if key != "channel" {
			q[key] = append([]string(nil), values...)
		}
	}
	if exactTarget {
		q.Set("target", runtime.GOOS+"-"+runtime.GOARCH)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func downloadCapabilityQuery(raw string) url.Values {
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	q := u.Query()
	if !q.Has("qbox_formats") {
		return nil
	}
	result := url.Values{}
	for _, key := range []string{"qbox_formats", "target", "host_version", "features", "channel"} {
		if values, ok := q[key]; ok {
			result[key] = values
		}
	}
	return result
}

// Only an authenticated catalog supplies metadata proof. A signed snapshot
// authenticates archive digests, not the fields of an unsigned products reply.
func (s *Server) signedStoreMetadata(ctx context.Context, base string, query url.Values) map[string]qboxstore.Release {
	result := map[string]qboxstore.Release{}
	u, err := parseHTTPURL(base)
	if err != nil {
		return result
	}
	endpoint := u.Scheme + "://" + u.Host + qboxstore.P2PBasePath + "/catalog?" + query.Encode()
	raw, hdr, err := fetchSigned(ctx, endpoint, s.cfg.AllowLoopbackStore)
	if err != nil {
		return result
	}
	pub := hdr.Get(qsign.HeaderPubkey)
	signedPath, _ := urlPath(endpoint)
	if _, err := qsign.VerifyBody(pub, signedPath, hdr.Get(qsign.HeaderTimestamp), hdr.Get(qsign.HeaderSignature), raw, time.Now()); err != nil {
		return result
	}
	if err := enforceStorePin(base, pub); err != nil {
		return result
	}
	trusted := isPinnedStoreSigner(base, pub)
	if !trusted && s.peers != nil {
		if pk, err := qsign.ParsePublic(pub); err == nil {
			trusted = s.peers.trusted(qsign.Fingerprint(pk), pub)
		}
	}
	if !trusted {
		return result
	}
	var catalog struct {
		Products  []qboxstore.CatalogProduct    `json:"products"`
		Selection *qboxstore.ClientCapabilities `json:"selection"`
	}
	if json.Unmarshal(raw, &catalog) != nil || checkStoreSelection(query, catalog.Selection) != nil {
		return result
	}
	for _, p := range catalog.Products {
		for _, r := range p.Releases {
			if catalog.Selection == nil && r.FormatVersion == qdex.Version2 {
				continue
			}
			result[p.Name+"\x00"+r.Version+"\x00"+strings.ToLower(r.Sha256)] = r
		}
	}
	return result
}

func (s *Server) projectStoreRelease(ctx context.Context, release qboxstore.Release, verified bool) storeReleaseView {
	target := runtime.GOOS + "-" + runtime.GOARCH
	view := storeReleaseView{Release: release, RuntimeRequirements: []storeRuntimeRequirement{}, Source: storeSourceView{SourceAvailability: release.Source, Status: "unknown"}, HostCompatibility: storeHostCompatibility{Status: "unknown", ReasonCode: "metadata_unverified", Message: "Package metadata has not been authenticated; installation verifies the actual archive.", Target: target, PackageSHA256: release.Sha256}}
	set := func(status, reason, message string) {
		view.HostCompatibility.Status = status
		view.HostCompatibility.ReasonCode = reason
		view.HostCompatibility.Message = message
	}
	if verified && release.Source != nil {
		if release.Source.Policy == "include" && release.Source.Available {
			view.Source.Status = "included"
		} else if release.Source.Policy == "omit" {
			view.Source.Status = "omitted"
		}
	}
	if release.Requirements != nil {
		for _, r := range release.Requirements.Runtime {
			if len(r.Targets) == 0 || slices.Contains(r.Targets, target) {
				view.RuntimeRequirements = append(view.RuntimeRequirements, storeRuntimeRequirement{ID: r.ID, Label: r.ID, Version: r.Version, Required: r.Required, State: "unknown"})
			}
		}
	} else {
		for _, r := range release.Runtime.Dependencies {
			view.RuntimeRequirements = append(view.RuntimeRequirements, storeRuntimeRequirement{ID: r.ID, Label: firstNonEmpty(r.Label, r.ID), Version: r.Version, Required: r.Required, State: "unknown"})
		}
	}
	_, digestErr := hex.DecodeString(release.Sha256)
	if !verified || len(release.Sha256) != 64 || digestErr != nil {
		return view
	}
	format := release.FormatVersion
	if format == "" {
		format = qdex.Version
	}
	if format != qdex.Version && format != qdex.Version2 {
		set("incompatible", "format_unsupported", "This host does not support the package format.")
		return view
	}
	if release.Compatibility == nil || len(release.Compatibility.Targets) == 0 {
		set("unknown", "legacy_target_unknown", "This legacy package does not declare an exact OS and CPU target.")
		return view
	}
	caps, _ := qboxstore.ParseClientCapabilities(storeCapabilityQuery("", true))
	if !caps.Matches(&qboxstore.Manifest{FormatVersion: format, Platforms: release.Platforms, Compatibility: release.Compatibility}) {
		set("incompatible", "host_constraints", "The package target, host version or required features do not match this host.")
		return view
	}
	if format == qdex.Version2 {
		if release.Admission == nil || release.Requirements == nil {
			set("unknown", "admission_metadata_missing", "Detailed package requirements will be checked from the archive at installation.")
			return view
		}
		targetFound := false
		for _, constraint := range release.Admission.Targets {
			if constraint.ID == target {
				targetFound = true
			}
			if constraint.ID == target && (constraint.MinOSVersion != "" || constraint.ABI != "" || len(constraint.Features) > 0) {
				set("unknown", "host_proof_missing", "This host has not established the requested OS, ABI or feature constraints.")
				return view
			}
		}
		if !targetFound {
			set("unknown", "admission_metadata_inconsistent", "Detailed target metadata does not prove support for this host.")
			return view
		}
		manifest := &installer.Manifest{FormatVersion: qdex.Version2, Package: &qdex.PackageV2{Requirements: *release.Requirements}}
		for _, l := range release.Admission.Launches {
			manifest.Package.Launches = append(manifest.Package.Launches, qdex.Launch{Target: l.Target, Readiness: l.Readiness, Shutdown: l.Shutdown, Limits: l.Limits, EnvRefs: l.EnvRefs})
		}
		if err := validateQBOX2ExecutionSupport(manifest); err != nil {
			set("incompatible", "execution_policy_unsupported", err.Error())
			return view
		}
		for _, group := range [][]qdex.Requirement{release.Requirements.Native, release.Requirements.External} {
			for _, r := range group {
				if r.Required && (len(r.Targets) == 0 || slices.Contains(r.Targets, target)) {
					set("unknown", "external_requirement_unverified", "A required native or external dependency has not been verified on this host.")
					return view
				}
			}
		}
		options, err := s.stackInstallOptions(ctx, manifest)
		for index := range view.RuntimeRequirements {
			r := &view.RuntimeRequirements[index]
			if actual, ok := options.Host.Requirements[r.ID]; ok && (r.Version == "" || r.Version == actual) {
				r.State = "ready"
			} else if r.Required {
				r.State = "missing"
			}
		}
		if err != nil {
			set("preparation_required", "runtime_preparation_required", "A required runtime or stack adapter needs preparation before installation.")
			return view
		}
	} else if len(view.RuntimeRequirements) > 0 {
		set("unknown", "legacy_runtime_unknown", "Legacy runtime requirements need verification from the package and this host.")
		return view
	}
	set("compatible", "host_requirements_met", "The authenticated package requirements match this host; installation still verifies archive bytes and publisher approval.")
	return view
}
