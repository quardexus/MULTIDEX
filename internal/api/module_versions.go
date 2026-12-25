// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/quardexus/multidex/internal/qboxstore"
)

func (s *Server) handleDeleteModuleVersion(w http.ResponseWriter, r *http.Request) {
	name, version := r.PathValue("name"), r.PathValue("version")
	if !moduleNameRe.MatchString(name) || !moduleVersionRe.MatchString(version) || len(name) > 128 || len(version) > 128 {
		jsonErr(w, "invalid app name or version", http.StatusBadRequest)
		return
	}
	channel, err := archivedReleaseChannel(r)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	_, releaseOperation, err := s.moduleOps.acquire(r.Context(), name)
	if err != nil {
		jsonErr(w, err.Error(), http.StatusConflict)
		return
	}
	defer releaseOperation()

	active := ""
	if cfg, cfgErr := s.dexus.GetModuleConfig(name); cfgErr == nil {
		active = cfg.Version
	} else {
		for _, module := range s.dexus.ListModules() {
			if module.Name == name {
				jsonErr(w, "cannot determine active module version: "+cfgErr.Error(), http.StatusInternalServerError)
				return
			}
		}
	}
	releases, err := s.store.ListReleases(name, false, "", channel)
	if err != nil {
		jsonErr(w, "read archived versions: "+err.Error(), http.StatusInternalServerError)
		return
	}
	found := false
	activeDigest := s.activeModulePackageDigest(name, active)
	for _, release := range releases {
		if release.Version != version {
			continue
		}
		found = true
		if active == version && (channel == "" || activeDigest == "" || strings.EqualFold(activeDigest, release.Sha256)) {
			jsonErr(w, "cannot delete the active version; activate another version or uninstall the app first", http.StatusConflict)
			return
		}
	}
	if !found {
		jsonErr(w, "archived version not found", http.StatusNotFound)
		return
	}
	removal, err := stageArchivedModuleVersion(s.store.Root(), name, version, channel)
	if err != nil {
		jsonErr(w, "delete archived version: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer removal.close()
	// Rescan before destroying the staged bytes: legacy flat releases can
	// become visible when the last channel release is removed.
	remaining, err := s.store.ListReleases(name, false, "")
	if err != nil {
		rollbackErr := removal.rollback()
		if rollbackErr != nil {
			s.invalidateProductCache(name)
		}
		jsonErr(w, errors.Join(fmt.Errorf("read remaining archived versions: %w", err), rollbackErr).Error(), http.StatusInternalServerError)
		return
	}
	latest := ""
	if len(remaining) > 0 {
		latest = remaining[0].Version
	}
	response := map[string]interface{}{"name": name, "version": version, "deleted": true, "active_version": active, "latest_version": latest}
	if err := removal.commit(); err != nil {
		// Directory renames already removed the version from the catalog. Do not
		// claim that the live archive is still present if trash cleanup fails.
		response["cleanup_error"] = err.Error()
		log.Printf("Archived %s v%s deleted, but cleanup failed: %v", name, version, err)
	}
	s.invalidateProductCache(name)
	if s.bus != nil {
		s.bus.Publish("module_version_deleted", map[string]interface{}{"name": name, "version": version})
		s.bus.Publish("sharing_changed", map[string]interface{}{"name": name})
	}
	jsonOK(w, response)
}

const deletedVersionPrefix = ".deleted-version-"

type archivedVersionPath struct {
	parent *os.Root
	name   string
	staged string
}

type archivedVersionRemoval struct {
	roots []*os.Root
	paths []archivedVersionPath
}

// The lifecycle coordinator serializes this operation with archive publication
// and activation. Pinned roots keep all renames/removals inside the archive;
// plain child directories prevent following another app's alias or a junction.
func stageArchivedModuleVersion(archive, name, version string, selectedChannels ...string) (_ *archivedVersionRemoval, resultErr error) {
	channel := ""
	if len(selectedChannels) > 0 {
		channel = selectedChannels[0]
	}
	if !validArchivedChannel(channel) {
		return nil, fmt.Errorf("invalid archive channel")
	}
	removal := &archivedVersionRemoval{}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, removal.rollback())
			removal.close()
		}
	}()
	root, err := os.OpenRoot(archive)
	if err != nil {
		return nil, err
	}
	removal.roots = append(removal.roots, root)
	product, err := openArchivedVersionDirectory(root, name)
	if err != nil {
		return nil, err
	}
	removal.roots = append(removal.roots, product)
	var parents []*os.Root
	if channel == "" || channel == qboxstore.ChannelStable {
		parents = append(parents, product) // Legacy flat stable layout.
	}
	for _, candidate := range []string{qboxstore.ChannelStable, qboxstore.ChannelBeta, qboxstore.ChannelNightly} {
		if channel != "" && candidate != channel {
			continue
		}
		parent, err := openArchivedVersionDirectory(product, candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		removal.roots = append(removal.roots, parent)
		parents = append(parents, parent)
	}
	for _, parent := range parents {
		info, err := parent.Lstat(version)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !plainArchivedVersionDirectory(info) {
			return nil, fmt.Errorf("archive version path is not a plain directory")
		}
		removal.paths = append(removal.paths, archivedVersionPath{parent: parent, name: version})
	}
	if len(removal.paths) == 0 {
		return nil, os.ErrNotExist
	}
	for index := range removal.paths {
		path := &removal.paths[index]
		staged := deletedVersionPrefix + rand.Text()
		if err := path.parent.Rename(path.name, staged); err != nil {
			return nil, err
		}
		path.staged = staged
	}
	return removal, nil
}

func plainArchivedVersionDirectory(info os.FileInfo) bool {
	return info.IsDir() && info.Mode()&os.ModeSymlink == 0 && !isPortableDexusReparsePoint(info)
}

func openArchivedVersionDirectory(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !plainArchivedVersionDirectory(before) {
		return nil, fmt.Errorf("archive component %q is not a plain directory", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := child.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		_ = child.Close()
		return nil, fmt.Errorf("archive component %q changed while opening", name)
	}
	return child, nil
}

func (r *archivedVersionRemoval) rollback() error {
	var errs []error
	for index := len(r.paths) - 1; index >= 0; index-- {
		path := &r.paths[index]
		if path.staged == "" {
			continue
		}
		if err := path.parent.Rename(path.staged, path.name); err != nil {
			errs = append(errs, fmt.Errorf("restore staged archive %q: %w", path.staged, err))
		} else {
			path.staged = ""
		}
	}
	return errors.Join(errs...)
}

func (r *archivedVersionRemoval) commit() error {
	var errs []error
	for _, path := range r.paths {
		if err := path.parent.RemoveAll(path.staged); err != nil {
			errs = append(errs, fmt.Errorf("remove staged archive %q: %w", path.staged, err))
		}
	}
	return errors.Join(errs...)
}

func (r *archivedVersionRemoval) close() {
	for index := len(r.roots) - 1; index >= 0; index-- {
		_ = r.roots[index].Close()
	}
}
