// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

// Manual bulk deletion of archived module versions: "Delete old versions" in
// the Versions dialog. Archived versions are deleted only by explicit user
// action, because they are used for rollback, export and to start agent edits.
// Nothing in this file runs on its own: no timer, no startup pass and no other
// operation calls it. The preview only reads; the deletion acts on the exact
// list a person confirmed.
//
// Per channel the active and the newest version stay. A version an "Edit from
// this version" chat started from is treated like any other archived version:
// the chat imported that package into its own app-build workspace when it was
// created and builds from that copy, never from the archive.

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/qboxstore"
)

// Why the bulk action keeps a version.
const (
	pruneKeepActive = "active"
	// The newest release of its channel.
	pruneKeepLatest = "latest"
	// Only in a deletion: the archived bytes differ from the confirmed preview.
	pruneKeepChanged = "changed"
)

// Outcome of one confirmed version.
const (
	pruneDeleted = "deleted"
	pruneKept    = "kept"
	// Not in the archive any more, e.g. a repeated request: nothing to do.
	pruneMissing = "missing"
	pruneFailed  = "failed"
)

// A confirmation lists archived versions of one module; this upper bound only
// rejects malformed or oversized payloads.
const maxPruneVersions = 10000

// stagePrunedVersion and commitPrunedVersion are the single delete's staging
// and cleanup; tests replace them to fail in the middle of a bulk deletion.
var (
	stagePrunedVersion  = stageArchivedModuleVersion
	commitPrunedVersion = (*archivedVersionRemoval).commit
)

var pruneDigestRe = regexp.MustCompile(`^[a-f0-9]{64}$`)

func pruneReleaseChannel(release qboxstore.Release) string {
	if release.Channel == "" {
		return qboxstore.ChannelStable
	}
	return release.Channel
}

func pruneKey(channel, version string) string { return channel + "/" + version }

type prunedVersion struct {
	Version     string    `json:"version"`
	Channel     string    `json:"channel"`
	Size        int64     `json:"size"`
	Sha256      string    `json:"sha256"`
	PublishedAt time.Time `json:"published_at"`
	Reasons     []string  `json:"reasons,omitempty"`
}

type versionPrunePlan struct {
	Delete []prunedVersion
	Keep   []prunedVersion
}

// planVersionPrune decides which archived releases the manual bulk action may
// delete: per channel it keeps the active release and the newest one, and
// offers every other release. releases must be newest first, as
// qboxstore.ListReleases returns them. The active rule is the single delete's:
// without the active package digest every release of the active version is
// treated as active.
func planVersionPrune(releases []qboxstore.Release, active, activeDigest string) versionPrunePlan {
	newest := map[string]bool{}
	plan := versionPrunePlan{Delete: []prunedVersion{}, Keep: []prunedVersion{}}
	for _, release := range releases {
		channel := pruneReleaseChannel(release)
		item := prunedVersion{Version: release.Version, Channel: channel, Size: release.Size, Sha256: strings.ToLower(release.Sha256), PublishedAt: release.PublishedAt}
		if active != "" && release.Version == active && (activeDigest == "" || strings.EqualFold(activeDigest, release.Sha256)) {
			item.Reasons = append(item.Reasons, pruneKeepActive)
		}
		if !newest[channel] {
			newest[channel] = true
			item.Reasons = append(item.Reasons, pruneKeepLatest)
		}
		if len(item.Reasons) == 0 {
			plan.Delete = append(plan.Delete, item)
		} else {
			plan.Keep = append(plan.Keep, item)
		}
	}
	return plan
}

// versionPruneState is everything one decision reads.
type versionPruneState struct {
	active       string
	activeDigest string
	releases     []qboxstore.Release
}

func (state versionPruneState) plan() versionPrunePlan {
	return planVersionPrune(state.releases, state.active, state.activeDigest)
}

func (state versionPruneState) latest() string {
	if len(state.releases) == 0 {
		return ""
	}
	return state.releases[0].Version
}

// readVersionPruneState reads the active version exactly as the single delete
// does. A module that is neither installed nor archived is unknown.
func (s *Server) readVersionPruneState(name string) (versionPruneState, int, error) {
	var state versionPruneState
	installed := false
	if cfg, err := s.dexus.GetModuleConfig(name); err == nil {
		state.active, installed = cfg.Version, true
	} else {
		for _, module := range s.dexus.ListModules() {
			if module.Name == name {
				return state, http.StatusInternalServerError, fmt.Errorf("cannot determine active module version: %w", err)
			}
		}
	}
	releases, err := s.store.ListReleases(name, false, "")
	if err != nil {
		return state, http.StatusInternalServerError, fmt.Errorf("read archived versions: %w", err)
	}
	if !installed && len(releases) == 0 {
		return state, http.StatusNotFound, errors.New("app is not installed and has no archived versions")
	}
	state.releases = releases
	state.activeDigest = s.activeModulePackageDigest(name, state.active)
	return state, 0, nil
}

func (s *Server) handleModuleVersionPrunePreview(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !moduleNameRe.MatchString(name) || len(name) > 128 {
		jsonErr(w, "invalid app name", http.StatusBadRequest)
		return
	}
	channel, err := archivedReleaseChannel(r)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	state, status, err := s.readVersionPruneState(name)
	if err != nil {
		jsonErr(w, err.Error(), status)
		return
	}
	plan := state.plan()
	deletions := filterPruneChannel(plan.Delete, channel)
	var size int64
	for _, item := range deletions {
		size += item.Size
	}
	jsonOK(w, map[string]interface{}{
		"name": name, "active_version": state.active, "latest_version": state.latest(),
		"delete": deletions, "keep": filterPruneChannel(plan.Keep, channel), "delete_size": size,
	})
}

func filterPruneChannel(items []prunedVersion, channel string) []prunedVersion {
	if channel == "" {
		return items
	}
	out := []prunedVersion{}
	for _, item := range items {
		if item.Channel == channel {
			out = append(out, item)
		}
	}
	return out
}

type pruneRequestItem struct {
	Version string `json:"version"`
	Channel string `json:"channel"`
	// The digest the person saw. A different archived package of the same
	// version is kept, never deleted on the strength of an older preview.
	Sha256 string `json:"sha256,omitempty"`
}

type pruneResult struct {
	Version      string   `json:"version"`
	Channel      string   `json:"channel"`
	Status       string   `json:"status"`
	Size         int64    `json:"size,omitempty"`
	Reasons      []string `json:"reasons,omitempty"`
	Error        string   `json:"error,omitempty"`
	CleanupError string   `json:"cleanup_error,omitempty"`
}

// handleModuleVersionPrune deletes the confirmed versions that are still
// deletable now. It decides under the per-app operation lock and with the
// single delete's rules, so a version activated, installed or re-packaged
// after the preview is kept. Every version is staged and committed on its
// own: a failure leaves the others deleted or intact, and a repeated request
// reports the versions it already removed as missing.
func (s *Server) handleModuleVersionPrune(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !moduleNameRe.MatchString(name) || len(name) > 128 {
		jsonErr(w, "invalid app name", http.StatusBadRequest)
		return
	}
	var body struct {
		Versions []pruneRequestItem `json:"versions"`
	}
	if err := decodeStrictJSONBody(w, r, 2<<20, &body); err != nil {
		jsonErr(w, "invalid request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(body.Versions) == 0 {
		jsonErr(w, "no versions to delete", http.StatusBadRequest)
		return
	}
	if len(body.Versions) > maxPruneVersions {
		jsonErr(w, "too many versions in one request", http.StatusBadRequest)
		return
	}
	requested := make([]pruneRequestItem, 0, len(body.Versions))
	seen := map[string]bool{}
	for _, item := range body.Versions {
		if !moduleVersionRe.MatchString(item.Version) || len(item.Version) > 128 {
			jsonErr(w, "invalid version", http.StatusBadRequest)
			return
		}
		if !qboxstore.ValidChannel(item.Channel) {
			jsonErr(w, "invalid archive channel; expected stable, beta or nightly", http.StatusBadRequest)
			return
		}
		if item.Sha256 != "" && !pruneDigestRe.MatchString(strings.ToLower(item.Sha256)) {
			jsonErr(w, "invalid sha256", http.StatusBadRequest)
			return
		}
		if key := pruneKey(item.Channel, item.Version); !seen[key] {
			seen[key] = true
			requested = append(requested, item)
		}
	}
	_, releaseOperation, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer releaseOperation()

	state, status, err := s.readVersionPruneState(name)
	if err != nil {
		jsonErr(w, err.Error(), status)
		return
	}
	plan := state.plan()
	keep := map[string][]string{}
	for _, item := range plan.Keep {
		keep[pruneKey(item.Channel, item.Version)] = item.Reasons
	}
	current := map[string]qboxstore.Release{}
	for _, release := range state.releases {
		current[pruneKey(pruneReleaseChannel(release), release.Version)] = release
	}
	results := make([]pruneResult, 0, len(requested))
	counts := map[string]int{pruneDeleted: 0, pruneKept: 0, pruneMissing: 0, pruneFailed: 0}
	var deleted []string
	var freed int64
	for _, item := range requested {
		result := pruneResult{Version: item.Version, Channel: item.Channel}
		key := pruneKey(item.Channel, item.Version)
		release, ok := current[key]
		switch {
		case !ok:
			result.Status = pruneMissing
		case item.Sha256 != "" && !strings.EqualFold(item.Sha256, release.Sha256):
			result.Status, result.Reasons = pruneKept, []string{pruneKeepChanged}
		case len(keep[key]) > 0:
			result.Status, result.Reasons = pruneKept, keep[key]
		default:
			removal, err := stagePrunedVersion(s.store.Root(), name, item.Version, item.Channel)
			if errors.Is(err, os.ErrNotExist) {
				result.Status = pruneMissing
				break
			}
			if err != nil {
				result.Status, result.Error = pruneFailed, err.Error()
				break
			}
			if err := commitPrunedVersion(removal); err != nil {
				// The renames already took the version out of the catalog.
				result.CleanupError = err.Error()
				log.Printf("Archived %s v%s (%s) deleted, but cleanup failed: %v", name, item.Version, item.Channel, err)
			}
			removal.close()
			result.Status, result.Size = pruneDeleted, release.Size
			freed += release.Size
			deleted = append(deleted, item.Version)
		}
		counts[result.Status]++
		results = append(results, result)
	}
	response := map[string]interface{}{
		"name": name, "results": results, "freed": freed, "active_version": state.active,
		"deleted": counts[pruneDeleted], "kept": counts[pruneKept], "missing": counts[pruneMissing], "failed": counts[pruneFailed],
	}
	if remaining, err := s.store.ListReleases(name, false, ""); err == nil {
		latest := ""
		if len(remaining) > 0 {
			latest = remaining[0].Version
		}
		response["latest_version"] = latest
	}
	if len(deleted) > 0 {
		log.Printf("Deleted %d old archived versions of %s on request (%d bytes)", len(deleted), name, freed)
		s.invalidateProductsCache()
		if s.bus != nil {
			// One event for the whole confirmation: every window re-reads the
			// list once instead of once per version.
			s.bus.Publish("module_version_deleted", map[string]interface{}{"name": name, "version": deleted[0], "versions": deleted})
			s.bus.Publish("sharing_changed", map[string]interface{}{"name": name})
		}
	}
	jsonOK(w, response)
}
