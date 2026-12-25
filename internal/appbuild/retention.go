// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

// An artifact directory can hold the current package name, the legacy name
// Load still falls back to, and a retired name that nothing reads.
const (
	packageFileName        = "package.qbox"
	legacyPackageFileName  = "package.qdex"
	retiredPackageFileName = "package.dex"
)

// ArchivedPackage is one archived release of an application.
type ArchivedPackage struct {
	Version string
	SHA256  string
}

// PackageArchived reports whether the archive holds exactly this packed
// candidate's version and package digest.
func PackageArchived(a Artifact, archived []ArchivedPackage) bool {
	if a.PackageSHA256 == "" {
		return false
	}
	for _, release := range archived {
		if release.Version == a.Manifest.Version && strings.EqualFold(release.SHA256, a.PackageSHA256) {
			return true
		}
	}
	return false
}

// PackageRetention decides which package files of complete artifacts no
// reader needs any more.
type PackageRetention struct {
	Now time.Time
	// An imported package copy is never read after its import committed; it
	// is still kept this long.
	ImportAge time.Duration
	// Archive lists the archived releases of one application.
	Archive func(app string) ([]ArchivedPackage, error)
}

// DropPackages removes the package files of imports older than ImportAge, of
// packed candidates whose exact package is already archived (installing them
// again is rejected anyway) and every retired package.dex. Records, refs and
// the shared source history stay, so sources.*, base_ref builds, forks and Go
// ancestry read exactly what they read before. Legacy records are left alone.
// Each decision is repeated under the application and repository locks.
func (w *Workspace) DropPackages(ctx context.Context, policy PackageRetention, onError func(ref string, err error)) (int, error) {
	entries, err := os.ReadDir(w.root)
	if err != nil {
		return 0, err
	}
	// The unlocked preview lists each archive once per pass; a drop it selects
	// is confirmed with a fresh listing under the locks.
	var cachedArchive func(string) ([]ArchivedPackage, error)
	if policy.Archive != nil {
		type listing struct {
			archived []ArchivedPackage
			err      error
		}
		listed := map[string]listing{}
		cachedArchive = func(app string) ([]ArchivedPackage, error) {
			result, ok := listed[app]
			if !ok {
				result.archived, result.err = policy.Archive(app)
				listed[app] = result
			}
			return result.archived, result.err
		}
	}
	dropped := 0
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return dropped, err
		}
		ref := entry.Name()
		if !entry.IsDir() || entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 || !refPattern.MatchString(ref) {
			continue
		}
		present := presentPackageFiles(filepath.Join(w.root, ref))
		if len(present) == 0 {
			continue
		}
		record, ok := w.peekRecord(ctx, ref)
		if !ok || record.Source == nil || !appPattern.MatchString(record.Binding.App) {
			continue
		}
		names, err := droppablePackages(record.Artifact, present, policy, cachedArchive)
		if err == nil && len(names) > 0 {
			var n int
			n, err = w.dropArtifactPackages(ctx, record.Owner, ref, record.Binding.App, policy)
			dropped += n
		}
		if err != nil {
			if ctxErr := checkContext(ctx); ctxErr != nil {
				return dropped, ctxErr
			}
			if onError != nil {
				onError(ref, err)
			}
		}
	}
	return dropped, nil
}

func (w *Workspace) dropArtifactPackages(ctx context.Context, owner, ref, app string, policy PackageRetention) (int, error) {
	releaseApp, err := w.sources.LockNamed(ctx, app)
	if err != nil {
		return 0, err
	}
	defer releaseApp()
	releaseStore, err := w.sources.Lock(ctx)
	if err != nil {
		return 0, err
	}
	defer releaseStore()
	a, err := w.loadRecord(ctx, owner, ref)
	if err != nil {
		return 0, err
	}
	if a.Source == nil || a.Binding.App != app {
		return 0, nil
	}
	dir := filepath.Join(w.root, ref)
	names, err := droppablePackages(a, presentPackageFiles(dir), policy, policy.Archive)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, name := range names {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed++
	}
	if removed > 0 {
		if err := securematerial.SyncDirectory(dir); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

func droppablePackages(a Artifact, present map[string]os.FileInfo, policy PackageRetention, archive func(string) ([]ArchivedPackage, error)) ([]string, error) {
	var names []string
	if _, ok := present[retiredPackageFileName]; ok {
		names = append(names, retiredPackageFileName)
	}
	var current []string
	for _, name := range []string{packageFileName, legacyPackageFileName} {
		if _, ok := present[name]; ok {
			current = append(current, name)
		}
	}
	switch {
	case len(current) == 0:
	case a.Kind == "source" && a.State == "source":
		for _, name := range current {
			if policy.Now.Sub(present[name].ModTime()) > policy.ImportAge {
				names = append(names, name)
			}
		}
	case a.Kind == "candidate" && a.State == "packed" && archive != nil:
		archived, err := archive(a.Binding.App)
		if err != nil {
			return names, err
		}
		if PackageArchived(a, archived) {
			names = append(names, current...)
		}
	}
	return names, nil
}

func presentPackageFiles(dir string) map[string]os.FileInfo {
	present := map[string]os.FileInfo{}
	for _, name := range []string{packageFileName, legacyPackageFileName, retiredPackageFileName} {
		if info, err := os.Lstat(filepath.Join(dir, name)); err == nil && info.Mode().IsRegular() {
			present[name] = info
		}
	}
	return present
}

// peekRecord reads a record without locks to learn its owner and application;
// every decision based on it is repeated under the locks.
func (w *Workspace) peekRecord(ctx context.Context, ref string) (savedArtifact, bool) {
	raw, err := readRegular(ctx, filepath.Join(w.root, ref, "record.json"), maxRecordBytes)
	if err != nil {
		return savedArtifact{}, false
	}
	var record savedArtifact
	if json.Unmarshal(raw, &record) != nil || record.Ref != ref || record.Owner == "" {
		return savedArtifact{}, false
	}
	return record, true
}

// Owners lists everybody who holds an artifact here.
func (w *Workspace) Owners(ctx context.Context) (map[string]bool, error) {
	entries, err := os.ReadDir(w.root)
	if err != nil {
		return nil, err
	}
	owners := map[string]bool{}
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if !entry.IsDir() || !refPattern.MatchString(entry.Name()) {
			continue
		}
		record, ok := w.peekRecord(ctx, entry.Name())
		if !ok {
			return nil, fmt.Errorf("the record of %q cannot be read", entry.Name())
		}
		owners[record.Owner] = true
	}
	return owners, nil
}

// DiscardOwners removes every artifact and ref that one of owners holds, such
// as those of a deleted conversation. Other owners' artifacts and the shared
// source objects are not touched.
func (w *Workspace) DiscardOwners(ctx context.Context, owners map[string]bool, onError func(ref string, err error)) (int, error) {
	if len(owners) == 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(w.root)
	if err != nil {
		return 0, err
	}
	discarded := 0
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return discarded, err
		}
		ref := entry.Name()
		if !entry.IsDir() || entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 || !refPattern.MatchString(ref) {
			continue
		}
		record, ok := w.peekRecord(ctx, ref)
		if !ok || !owners[record.Owner] {
			continue
		}
		if err := w.Discard(ctx, record.Owner, ref); err != nil {
			if ctxErr := checkContext(ctx); ctxErr != nil {
				return discarded, ctxErr
			}
			if onError != nil {
				onError(ref, err)
			}
			continue
		}
		discarded++
	}
	return discarded, nil
}
