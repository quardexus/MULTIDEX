// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package qboxstore provides a small filesystem-backed catalog for .qbox
// packages. It is intentionally independent from Multidex UI code so it can be
// embedded into Multidex or served by the standalone qbox-store binary.
package qboxstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/quardexus/multidex/internal/qdex"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Store is a filesystem-backed .qbox archive.
type Store struct {
	root      string
	archiveMu sync.Mutex
	// metaMu keeps metadata.json closed while it is replaced: Windows refuses to replace an open file.
	metaMu       sync.RWMutex
	changeSeq    atomic.Uint64
	productSeqMu sync.Mutex
	productSeq   map[string]uint64
	inspectedMu  sync.Mutex
	inspected    map[string]inspectedArchive
}

// inspectedArchive is what the last look into a saved package found.
type inspectedArchive struct {
	manifest *Manifest // shared by every listing, never changed
	digest   string    // from the file beside it
	files    [2]savedFile
	seq      uint64
}

type savedFile struct {
	size     int64
	modified time.Time
}

// inspect reads a package with its recorded checksum again only after a change; ok is false without a checksum.
func (s *Store) inspect(name, path string, info os.FileInfo, beside []os.DirEntry) (found inspectedArchive, ok bool, err error) {
	at := slices.IndexFunc(beside, func(entry os.DirEntry) bool { return entry.Name() == filepath.Base(path)+".sha256" })
	if at < 0 {
		return found, false, nil
	}
	sum, err := beside[at].Info()
	if err != nil {
		return found, false, nil
	}
	files := [2]savedFile{{info.Size(), info.ModTime()}, {sum.Size(), sum.ModTime()}}
	seq := s.ProductChangeSeq(name)
	s.inspectedMu.Lock()
	known, seen := s.inspected[path]
	s.inspectedMu.Unlock()
	if seen && known.seq == seq && known.files == files {
		return known, true, nil
	}
	digest, ok := readChecksumSidecar(path)
	if !ok {
		return found, false, nil
	}
	manifest, size, err := inspectStableLocalArchive(path, true)
	if err != nil {
		return found, true, err
	}
	files[0].size = size
	found = inspectedArchive{manifest: manifest, digest: digest, files: files, seq: seq}
	s.inspectedMu.Lock()
	defer s.inspectedMu.Unlock()
	if s.inspected == nil {
		s.inspected = map[string]inspectedArchive{}
	}
	s.inspected[path] = found
	return found, true, nil
}

// ChangeSeq increments whenever Store.Archive writes or updates an archive,
// letting callers bound read-after-write cache freshness without hashing files.
func (s *Store) ChangeSeq() uint64 {
	return s.changeSeq.Load()
}

// ProductChangeSeq returns the monotonic mutation counter for a single product,
// so archiving an unrelated product does not invalidate another product's cache.
func (s *Store) ProductChangeSeq(name string) uint64 {
	s.productSeqMu.Lock()
	seq := s.productSeq[name]
	s.productSeqMu.Unlock()
	return seq
}

func (s *Store) bumpProductSeq(name string) {
	s.changeSeq.Add(1)
	s.productSeqMu.Lock()
	if s.productSeq == nil {
		s.productSeq = make(map[string]uint64)
	}
	s.productSeq[name]++
	s.productSeqMu.Unlock()
}

func checkRealDirectory(path string) (bool, error) {
	info, err := os.Lstat(path)
	return realDirectory(path, info, err)
}

func realDirectory(path string, info os.FileInfo, err error) (bool, error) {
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || isArchiveReparsePoint(info) {
		return false, fmt.Errorf("refusing symlinked archive directory %q", filepath.Base(path))
	}
	return info.IsDir(), nil
}

// New creates a Store rooted at root.
func New(root string) (*Store, error) {
	if root == "" {
		return nil, errors.New("QBOX store root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &Store{root: abs}, nil
}

// Root returns the absolute store root path.
func (s *Store) Root() string {
	return s.root
}

// Ensure creates the store root and metadata file if needed.
func (s *Store) Ensure() error {
	if err := os.MkdirAll(s.root, 0755); err != nil {
		return err
	}
	_, err := s.loadMetadata()
	return err
}

// Archive copies src into the catalog using manifest name/version under the
// given channel. Empty channel defaults to "stable".
func (s *Store) Archive(src string, channels ...string) (*Product, error) {
	s.archiveMu.Lock()
	defer s.archiveMu.Unlock()
	if !qdex.IsPackage(src) {
		return nil, errors.New("file must have .qbox extension")
	}
	channel := ChannelStable
	if len(channels) > 0 && channels[0] != "" {
		channel = channels[0]
	}
	if !ValidChannel(channel) {
		return nil, fmt.Errorf("invalid channel %q", channel)
	}

	m, err := ReadManifest(src)
	if err != nil {
		return nil, err
	}
	if err := s.Ensure(); err != nil {
		return nil, err
	}

	releaseDir := filepath.Join(s.root, m.Name, channel, m.Version)
	extension := qdex.ArchiveExtension(m.FormatVersion)
	// A filename migration is not a format migration. Inspect the signed
	// manifest so renaming .qdex to .qbox preserves the original format while
	// changing the format under an existing version still fails.
	existingDirs := []string{releaseDir, filepath.Join(s.root, m.Name, m.Version)}
	for _, otherChannel := range []string{ChannelStable, ChannelBeta, ChannelNightly} {
		if otherChannel != channel {
			existingDirs = append(existingDirs, filepath.Join(s.root, m.Name, otherChannel, m.Version))
		}
	}
	idempotentPath := ""
	for _, existingDir := range existingDirs {
		sameChannel := existingDir == releaseDir || channel == ChannelStable && existingDir == filepath.Join(s.root, m.Name, m.Version)
		entries, err := os.ReadDir(existingDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("inspect existing package format: %w", err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !qdex.IsPackage(entry.Name()) || strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())) != m.Name+"-"+m.Version {
				continue
			}
			existingPath := filepath.Join(existingDir, entry.Name())
			existing, err := ReadManifest(existingPath)
			if err != nil {
				if !sameChannel && m.FormatVersion != "2.0" {
					continue
				}
				return nil, fmt.Errorf("inspect existing package format: %w", err)
			}
			// QBOX2 binds app@version globally; v1 retains its historical
			// channel-local replacement policy and untouched archive bytes.
			if !sameChannel && m.FormatVersion != "2.0" && existing.FormatVersion != "2.0" {
				continue
			}
			if existing.FormatVersion != m.FormatVersion {
				return nil, fmt.Errorf("package format changed for existing release %s %s; publish a new application version", m.Name, m.Version)
			}
			if m.FormatVersion == "2.0" {
				incomingHash, hashErr := fileSHA256(src)
				if hashErr != nil {
					return nil, hashErr
				}
				existingHash, hashErr := fileSHA256(existingPath)
				if hashErr != nil {
					return nil, hashErr
				}
				if incomingHash != existingHash {
					return nil, fmt.Errorf("QBOX2 release %s %s is immutable; publish a new version", m.Name, m.Version)
				}
				if sameChannel {
					idempotentPath = existingPath
				}
			}
		}
	}
	if idempotentPath != "" {
		if err := s.ExportArchiveDescriptor(idempotentPath, m.Name, m.Version, channel); err != nil {
			return nil, err
		}
		md, err := s.loadMetadata()
		if err != nil {
			return nil, err
		}
		s.changeSeq.Add(1)
		return s.productFromManifest(*m, md.Apps[m.Name], true), nil
	}
	if err := os.MkdirAll(releaseDir, 0755); err != nil {
		return nil, err
	}
	filename := fmt.Sprintf("%s-%s%s", m.Name, m.Version, extension)
	dst := filepath.Join(releaseDir, filename)
	// Write the archive and its sidecar atomically; remove any stale sidecar
	// before replacing an existing archive so a concurrent local reader never
	// pairs the previous checksum with newly written bytes.
	_ = os.Remove(dst + ".sha256")
	if err := copyFile(src, dst); err != nil {
		return nil, err
	}
	// Any subsequent error leaves dst on disk, so always advance the sequence
	// counter to keep read caches consistent with on-disk state.
	defer s.bumpProductSeq(m.Name)
	digest, err := fileSHA256(dst)
	if err != nil {
		return nil, fmt.Errorf("hash %s: %w", filename, err)
	}
	if err := writeFileAtomic(dst+".sha256", []byte(digest+"  "+filename+"\n"), 0644); err != nil {
		return nil, fmt.Errorf("write checksum for %s: %w", filename, err)
	}

	md, err := s.loadMetadata()
	if err != nil {
		return nil, err
	}
	app := md.Apps[m.Name]
	app.DisplayName = m.DisplayName
	app.Description = m.Description
	app.Category = m.Category
	app.Type = m.Type
	app.Frontend = m.Frontend
	app.Icon = m.Icon
	app.Platforms = append([]string(nil), m.Platforms...)
	app.Runtime = m.Runtime
	app.Dependencies = append(qdex.Dependencies(nil), m.Dependencies...)
	app.UpdatedAt = time.Now().UTC()
	md.Apps[m.Name] = app
	if err := s.saveMetadata(md); err != nil {
		return nil, err
	}
	if err := s.ExportArchiveDescriptor(dst, m.Name, m.Version, channel); err != nil {
		return nil, err
	}
	return s.productFromManifest(*m, app, true), nil
}

// ValidName reports whether name is a valid qboxstore product identifier.
func ValidName(name string) bool {
	return validName(name)
}

// SetShared updates the per-app sharing flag.
func (s *Store) SetShared(name string, shared bool) error {
	if !validName(name) {
		return fmt.Errorf("invalid product name %q", name)
	}
	s.archiveMu.Lock()
	defer s.archiveMu.Unlock()
	if err := s.Ensure(); err != nil {
		return err
	}
	md, err := s.loadMetadata()
	if err != nil {
		return err
	}
	app := md.Apps[name]
	app.Shared = shared
	app.UpdatedAt = time.Now().UTC()
	md.Apps[name] = app
	if err := s.saveMetadata(md); err != nil {
		return err
	}
	s.bumpProductSeq(name)
	return nil
}

// SetSharedBulk replaces sharing flags for known apps.
func (s *Store) SetSharedBulk(flags map[string]bool) error {
	for name := range flags {
		if !validName(name) {
			return fmt.Errorf("invalid product name %q", name)
		}
	}
	s.archiveMu.Lock()
	defer s.archiveMu.Unlock()
	if err := s.Ensure(); err != nil {
		return err
	}
	md, err := s.loadMetadata()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for name, shared := range flags {
		app := md.Apps[name]
		app.Shared = shared
		app.UpdatedAt = now
		md.Apps[name] = app
	}
	if err := s.saveMetadata(md); err != nil {
		return err
	}
	for name := range flags {
		s.bumpProductSeq(name)
	}
	return nil
}

// ListProducts returns latest app summaries. If publicOnly is true, disabled
// apps are omitted. Channel filters releases; empty means all channels.
func (s *Store) ListProducts(publicOnly bool, channels ...string) ([]Product, error) {
	if err := s.Ensure(); err != nil {
		return nil, err
	}
	channel := ""
	if len(channels) > 0 {
		channel = channels[0]
	}
	if channel != "" && !ValidChannel(channel) {
		return nil, fmt.Errorf("invalid channel %q", channel)
	}
	md, err := s.loadMetadata()
	if err != nil {
		return nil, err
	}

	names, err := s.productNames()
	if err != nil {
		return nil, err
	}
	for name := range md.Apps {
		if validName(name) && !contains(names, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	products := make([]Product, 0, len(names))
	for _, name := range names {
		app := md.Apps[name]
		if publicOnly && !app.Shared {
			continue
		}
		product := Product{
			Icon:         app.Icon,
			Name:         name,
			DisplayName:  app.DisplayName,
			Description:  app.Description,
			Category:     app.Category,
			Type:         app.Type,
			Frontend:     app.Frontend,
			Platforms:    append([]string(nil), app.Platforms...),
			Runtime:      app.Runtime,
			Dependencies: append(qdex.Dependencies(nil), app.Dependencies...),
			Shared:       app.Shared,
			UpdatedAt:    app.UpdatedAt,
		}
		releases, err := s.listReleasesForScope(name, channel, "", publicOnly)
		if err != nil {
			return nil, err
		}
		if len(releases) > 0 {
			latest := releases[0]
			if latest.manifest != nil {
				// Per-app metadata remembers the last Archive call, which may be
				// an older version or another channel. Use the selected release's
				// entire manifest, including intentionally empty/false fields.
				product = *s.productFromManifest(*latest.manifest, app, true)
				product.Name = name
			}
			product.Version = latest.Version
			product.Archived = true
		}
		product.Channels = s.productChannels(name)
		products = append(products, product)
	}
	return products, nil
}

// ListReleases returns archived releases for a product, sorted newest first.
// Channel filters; empty means all channels.
func (s *Store) ListReleases(name string, publicOnly bool, baseURL string, channels ...string) ([]Release, error) {
	if !validName(name) {
		return nil, fmt.Errorf("invalid product name %q", name)
	}
	md, err := s.loadMetadata()
	if err != nil {
		return nil, err
	}
	if publicOnly && !md.Apps[name].Shared {
		return nil, nil
	}
	channel := ""
	if len(channels) > 0 {
		channel = channels[0]
	}
	if channel != "" && !ValidChannel(channel) {
		return nil, fmt.Errorf("invalid channel %q", channel)
	}
	return s.listReleasesForScope(name, channel, baseURL, publicOnly)
}

// ListArchivedVersions returns the valid archived version strings for a product
// in the exact same order as ListReleases(name, false, ""), without hashing
// archive payloads or artifact blobs. Used by latency-sensitive identity routes
// (/api/v1/self) where modules verify frame credentials under tight timeouts.
func (s *Store) ListArchivedVersions(name string) ([]string, error) {
	if !validName(name) {
		return nil, fmt.Errorf("invalid product name %q", name)
	}
	productDir := filepath.Join(s.root, name)
	ok, err := checkRealDirectory(productDir)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []string{}, nil
	}
	type archivedVersion struct {
		version string
		channel string
	}
	var items []archivedVersion
	scanDir := func(ch, dir string) ([]archivedVersion, error) {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var found []archivedVersion
		for _, entry := range entries {
			if !validVersion(entry.Name()) {
				continue
			}
			version := entry.Name()
			versionDir := filepath.Join(dir, version)
			info, err := entry.Info()
			dirOK, err := realDirectory(versionDir, info, err)
			if err != nil {
				return nil, err
			}
			if !dirOK {
				continue
			}
			ok, err := s.versionArchiveValid(name, version, versionDir)
			if err != nil {
				return nil, err
			}
			if ok {
				found = append(found, archivedVersion{version: version, channel: ch})
			}
		}
		return found, nil
	}
	for _, ch := range []string{ChannelStable, ChannelBeta, ChannelNightly} {
		chDir := filepath.Join(productDir, ch)
		ok, err := checkRealDirectory(chDir)
		if err != nil {
			return nil, err
		}
		if ok {
			found, err := scanDir(ch, chDir)
			if err != nil {
				return nil, err
			}
			items = append(items, found...)
		}
	}
	canonical := map[string]bool{}
	for _, item := range items {
		if item.channel == ChannelStable {
			canonical[item.version] = true
		}
	}
	flat, err := scanDir(ChannelStable, productDir)
	if err != nil {
		return nil, err
	}
	for _, item := range flat {
		if !canonical[item.version] && !s.hasCanonicalArchive(name, item.version) {
			items = append(items, item)
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if version := compareVersions(items[i].version, items[j].version); version != 0 {
			return version > 0
		}
		priority := map[string]int{ChannelStable: 0, ChannelBeta: 1, ChannelNightly: 2}
		return priority[items[i].channel] < priority[items[j].channel]
	})
	versions := make([]string, 0, len(items))
	for _, item := range items {
		versions = append(versions, item.version)
	}
	return versions, nil
}

func (s *Store) versionArchiveValid(name, version, versionDir string) (bool, error) {
	entries, err := os.ReadDir(versionDir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	prefix := name + "-" + version
	sort.SliceStable(entries, func(i, j int) bool {
		return strings.EqualFold(filepath.Ext(entries[i].Name()), qdex.Extension) &&
			!strings.EqualFold(filepath.Ext(entries[j].Name()), qdex.Extension)
	})
	for _, entry := range entries {
		if entry.IsDir() || !qdex.IsPackage(entry.Name()) || strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())) != prefix {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return false, nil
		}
		archivePath := filepath.Join(versionDir, entry.Name())
		found, recorded, err := s.inspect(name, archivePath, info, entries)
		if !recorded {
			found.manifest, _, err = inspectStableLocalArchive(archivePath, false)
		}
		return err == nil && found.manifest.Name == name && found.manifest.Version == version, nil
	}
	return false, nil
}

// OpenRelease opens one archived package for local platform use. When channel
// is omitted, stable wins over beta and nightly if the same version exists in
// more than one channel. The caller must close the returned file.
func (s *Store) OpenRelease(name, version string, channels ...string) (*os.File, Release, error) {
	if !validName(name) || !validVersion(version) {
		return nil, Release{}, errors.New("invalid release")
	}
	channel := ""
	if len(channels) > 0 {
		channel = channels[0]
	}
	if channel != "" && !ValidChannel(channel) {
		return nil, Release{}, fmt.Errorf("invalid channel %q", channel)
	}

	search := []string{channel}
	if channel == "" {
		search = []string{ChannelStable, ChannelBeta, ChannelNightly}
	}
	for _, ch := range search {
		releases, err := s.listReleasesInternal(name, ch, "")
		if err != nil {
			return nil, Release{}, err
		}
		for _, release := range releases {
			if release.Version != version {
				continue
			}
			path, err := s.downloadPath(name, version, release.Filename, false, release.Channel)
			if err != nil {
				return nil, Release{}, err
			}
			file, err := os.Open(path)
			if err != nil {
				return nil, Release{}, err
			}
			return file, release, nil
		}
	}
	return nil, Release{}, fmt.Errorf("release %s v%s not found", name, version)
}

// ── internal ────────────────────────────────────────────────────────────────

// productChannels returns which channels have releases for a product.
func (s *Store) productChannels(name string) []string {
	productDir := filepath.Join(s.root, name)
	var channels []string
	for _, ch := range []string{ChannelStable, ChannelBeta, ChannelNightly} {
		chDir := filepath.Join(productDir, ch)
		if info, err := os.Stat(chDir); err == nil && info.IsDir() {
			channels = append(channels, ch)
		}
	}
	// Flat archives remain stable history even after beta/nightly are added.
	if s.hasFlatVersionDirs(name) && (len(channels) == 0 || channels[0] != ChannelStable) {
		channels = append([]string{ChannelStable}, channels...)
	}
	return channels
}

// hasFlatVersionDirs checks if the product dir has version dirs directly (old layout).
func (s *Store) hasFlatVersionDirs(name string) bool {
	productDir := filepath.Join(s.root, name)
	entries, err := os.ReadDir(productDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() && validVersion(e.Name()) {
			return true
		}
	}
	return false
}

// listReleasesInternal scans for releases, handling both channel and flat layouts.
func (s *Store) listReleasesInternal(name, channel, baseURL string) ([]Release, error) {
	return s.listReleasesForScope(name, channel, baseURL, false)
}

func (s *Store) listPublicReleasesInternal(name, channel, baseURL string) ([]Release, error) {
	return s.listReleasesForScope(name, channel, baseURL, true)
}

func (s *Store) listReleasesForScope(name, channel, baseURL string, excludeDigestMismatch bool) ([]Release, error) {
	md, err := s.loadMetadata()
	if err != nil {
		return nil, err
	}
	app := md.Apps[name]

	productDir := filepath.Join(s.root, name)
	ok, err := checkRealDirectory(productDir)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []Release{}, nil
	}

	var releases []Release

	// Determine which channels to scan
	channelsToScan := []string{channel}
	if channel == "" {
		channelsToScan = []string{ChannelStable, ChannelBeta, ChannelNightly}
	}

	for _, ch := range channelsToScan {
		chDir := filepath.Join(productDir, ch)
		chOK, err := checkRealDirectory(chDir)
		if err != nil {
			return nil, err
		}
		if chOK {
			rels, err := s.scanVersionDirs(name, ch, chDir, baseURL, app, excludeDigestMismatch)
			if err != nil {
				return nil, err
			}
			releases = append(releases, rels...)
		}
	}

	// Flat stable history remains visible after the first channel-based
	// release. A canonical stable archive wins a duplicate version; beta and
	// nightly releases do not shadow the independent stable history.
	if channel == "" || channel == ChannelStable {
		canonical := map[string]bool{}
		for _, release := range releases {
			if release.Channel == ChannelStable {
				canonical[release.Version] = true
			}
		}
		rels, err := s.scanVersionDirs(name, ChannelStable, productDir, baseURL, app, excludeDigestMismatch)
		if err != nil {
			return nil, err
		}
		for _, release := range rels {
			if !canonical[release.Version] && !s.hasCanonicalArchive(name, release.Version) {
				releases = append(releases, release)
			}
		}
	}

	sort.SliceStable(releases, func(i, j int) bool {
		if version := compareVersions(releases[i].Version, releases[j].Version); version != 0 {
			return version > 0
		}
		priority := map[string]int{ChannelStable: 0, ChannelBeta: 1, ChannelNightly: 2}
		return priority[releases[i].Channel] < priority[releases[j].Channel]
	})
	return releases, nil
}

// A canonical archive also shadows flat storage when malformed. Otherwise a
// catalog could describe the flat bytes while its URL serves different bytes.
func (s *Store) hasCanonicalArchive(name, version string) bool {
	entries, err := os.ReadDir(filepath.Join(s.root, name, ChannelStable, version))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() && qdex.IsPackage(entry.Name()) && strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())) == name+"-"+version {
			return true
		}
	}
	return false
}

// scanVersionDirs scans a directory for version subdirectories containing .qbox files.
func (s *Store) scanVersionDirs(name, channel, dir, baseURL string, app appMetadata, excludeDigestMismatch bool) ([]Release, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var releases []Release
	for _, entry := range entries {
		if !validVersion(entry.Name()) {
			continue
		}
		version := entry.Name()
		versionDir := filepath.Join(dir, version)
		info, err := entry.Info()
		dirOK, err := realDirectory(versionDir, info, err)
		if err != nil {
			return nil, err
		}
		if !dirOK {
			continue
		}
		rel, ok, err := s.releaseFromDir(name, channel, version, versionDir, baseURL, app, excludeDigestMismatch)
		if err != nil {
			return nil, err
		}
		if ok {
			releases = append(releases, rel)
		}
	}
	return releases, nil
}

// releaseFromDir finds the .qbox file in a version directory and builds a Release.
func (s *Store) releaseFromDir(name, channel, version, versionDir, baseURL string, app appMetadata, excludeDigestMismatch bool) (Release, bool, error) {
	entries, err := os.ReadDir(versionDir)
	if os.IsNotExist(err) {
		return Release{}, false, nil
	}
	if err != nil {
		return Release{}, false, err
	}

	prefix := name + "-" + version
	// QBox wins if a migrated archive and its old filename both remain.
	sort.SliceStable(entries, func(i, j int) bool {
		return strings.EqualFold(filepath.Ext(entries[i].Name()), qdex.Extension) &&
			!strings.EqualFold(filepath.Ext(entries[j].Name()), qdex.Extension)
	})
	for _, entry := range entries {
		if entry.IsDir() || !qdex.IsPackage(entry.Name()) || strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())) != prefix {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return Release{}, false, err
		}
		archivePath := filepath.Join(versionDir, entry.Name())
		var (
			manifest *Manifest
			size     int64
			digest   string
		)
		if !excludeDigestMismatch {
			// Local archive listings preserve the recorded .sha256 digest even
			// if archive bytes changed, so re-hashing the whole package twice on
			// every scan only wastes gigabytes of I/O; activation/export still
			// hashes the actual archive bytes before trusting them.
			if found, ok, err := s.inspect(name, archivePath, info, entries); ok {
				if err != nil || found.manifest.Name != name || found.manifest.Version != version {
					// Unknown/malformed packages are not evidence of legacy compatibility.
					return Release{}, false, nil
				}
				manifest, size, digest = found.manifest, found.files[0].size, found.digest
			}
		}
		if manifest == nil {
			var actualDigest string
			var err error
			manifest, size, actualDigest, err = inspectStableCatalogArchive(archivePath)
			if err != nil || manifest.Name != name || manifest.Version != version {
				// Unknown/malformed packages are not evidence of legacy compatibility.
				return Release{}, false, nil
			}
			digest = actualDigest
			if recorded, ok := readChecksumSidecar(archivePath); ok {
				if recorded != actualDigest {
					if excludeDigestMismatch {
						// Public catalogs must never advertise an archive whose
						// bytes disagree with its recorded checksum.
						return Release{}, false, nil
					}
					// Preserve the recorded digest for local integrity checks
					// instead of silently trusting substituted archive bytes.
					digest = recorded
				}
			} else {
				backfillChecksumSidecar(archivePath, actualDigest)
			}
		}
		rel := Release{
			DisplayName:   manifest.DisplayName,
			Description:   manifest.Description,
			Category:      manifest.Category,
			Type:          manifest.Type,
			Frontend:      manifest.Frontend,
			Icon:          manifest.Icon,
			FormatVersion: effectiveCatalogFormat(manifest.FormatVersion),
			Compatibility: manifest.Compatibility,
			Source:        manifest.Source,
			Requirements:  manifest.Requirements,
			Admission:     manifest.Admission,
			Version:       version,
			Channel:       channel,
			Filename:      strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())) + qdex.Extension,
			Size:          size,
			Sha256:        digest,
			PublishedAt:   info.ModTime().UTC(),
			BuiltAt:       manifest.builtAt,
			Platforms:     append([]string(nil), manifest.Platforms...),
			Runtime:       manifest.Runtime,
			Dependencies:  append(qdex.Dependencies(nil), manifest.Dependencies...),
			BasedOn:       manifest.BasedOn,
			manifest:      manifest,
		}
		// Read notes.md if present
		notesPath := filepath.Join(versionDir, "notes.md")
		if data, err := os.ReadFile(notesPath); err == nil {
			rel.Notes = string(data)
		}
		if baseURL != "" {
			rel.DownloadURL = strings.TrimRight(baseURL, "/") + "/" + name + "/download/" + version + "/" + rel.Filename + "?channel=" + url.QueryEscape(channel)
		}
		return rel, true, nil
	}
	return Release{}, false, nil
}

func (s *Store) downloadPath(name, version, filename string, publicOnly bool, channels ...string) (string, error) {
	if !validName(name) || !validVersion(version) || !validFilename(filename) {
		return "", errors.New("invalid download path")
	}
	channel := ""
	if len(channels) > 0 {
		channel = channels[0]
	}
	if channel != "" && !ValidChannel(channel) {
		return "", fmt.Errorf("invalid channel %q", channel)
	}
	if publicOnly {
		md, err := s.loadMetadata()
		if err != nil {
			return "", err
		}
		if !md.Apps[name].Shared {
			return "", errors.New("product is not shared")
		}
	}
	// Explicit channels never fall through to another channel. Legacy flat
	// archives belong to stable, including its priority in channel-less URLs.
	productDir := filepath.Join(s.root, name)
	search := []string{channel}
	if channel == "" {
		search = []string{ChannelStable, ChannelBeta, ChannelNightly}
	}
	for _, ch := range search {
		dirs := []string{filepath.Join(productDir, ch, version)}
		if ch == ChannelStable {
			dirs = append(dirs, filepath.Join(productDir, version))
		}
		stem := strings.TrimSuffix(filename, filepath.Ext(filename))
		for _, dir := range dirs {
			// Both public QBox links and hidden legacy aliases resolve to the
			// same canonical bytes, with old storage as a read-only fallback.
			for _, suffix := range []string{qdex.Extension, qdex.LegacyExtension} {
				candidate := filepath.Join(dir, stem+suffix)
				if s.isValidStorePath(candidate) {
					return candidate, nil
				}
				// Older publishers may have written uppercase suffixes on
				// case-sensitive filesystems; they remain valid legacy reads.
				entries, _ := os.ReadDir(dir)
				for _, entry := range entries {
					ext := filepath.Ext(entry.Name())
					if !entry.IsDir() && strings.TrimSuffix(entry.Name(), ext) == stem && strings.EqualFold(ext, suffix) {
						candidate = filepath.Join(dir, entry.Name())
						if s.isValidStorePath(candidate) {
							return candidate, nil
						}
					}
				}
			}
		}
	}
	return "", errors.New("file not found")
}

func (s *Store) isValidStorePath(path string) bool {
	rel, err := filepath.Rel(s.root, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return false
	}
	current := s.root
	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if i == len(parts)-1 {
			return info.Mode().IsRegular()
		}
		if !info.IsDir() {
			return false
		}
	}
	return false
}

func (s *Store) productFromManifest(m Manifest, app appMetadata, archived bool) *Product {
	return &Product{
		Icon:          m.Icon,
		FormatVersion: effectiveCatalogFormat(m.FormatVersion),
		Compatibility: m.Compatibility,
		Source:        m.Source,
		Requirements:  m.Requirements,
		Admission:     m.Admission,
		Name:          m.Name,
		DisplayName:   m.DisplayName,
		Version:       m.Version,
		Description:   m.Description,
		Category:      m.Category,
		Type:          m.Type,
		Frontend:      m.Frontend,
		Platforms:     append([]string(nil), m.Platforms...),
		Runtime:       m.Runtime,
		Dependencies:  append(qdex.Dependencies(nil), m.Dependencies...),
		Shared:        app.Shared,
		Archived:      archived,
		UpdatedAt:     app.UpdatedAt,
	}
}

func (s *Store) productNames() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && validName(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func (s *Store) loadMetadata() (*metadata, error) {
	if err := os.MkdirAll(s.root, 0755); err != nil {
		return nil, err
	}
	path := filepath.Join(s.root, metadataFile)
	s.metaMu.RLock()
	data, err := os.ReadFile(path)
	s.metaMu.RUnlock()
	if os.IsNotExist(err) {
		md := &metadata{Apps: map[string]appMetadata{}}
		return md, s.saveMetadata(md)
	}
	if err != nil {
		return nil, err
	}
	var md metadata
	if err := json.Unmarshal(data, &md); err != nil {
		return nil, err
	}
	if md.Apps == nil {
		md.Apps = map[string]appMetadata{}
	}
	return &md, nil
}

func (s *Store) saveMetadata(md *metadata) error {
	if md.Apps == nil {
		md.Apps = map[string]appMetadata{}
	}
	data, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return err
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return writeMetadataAtomic(filepath.Join(s.root, metadataFile), data, 0o644)
}
