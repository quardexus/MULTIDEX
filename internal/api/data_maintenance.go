// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbuild"
	"github.com/quardexus/multidex/internal/qboxstore"
	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	packageSnapshotMinAge = 24 * time.Hour
	importPackageMinAge   = 24 * time.Hour
)

// Every one of these creators removes its own copy when its operation ends;
// only an interrupted operation leaves one behind.
var (
	packageSnapshotLeftover = regexp.MustCompile(`^(\.archived-version-|\.candidate-|\.installed-package-|export-)[0-9]+\.qbox$`)
	plexusPackageLeftover   = regexp.MustCompile(`^[0-9a-f]{64}\.qbox$`)
)

// mcpJournalAge is how long a repeated MCP request still gets its saved receipt.
const mcpJournalAge = 30 * 24 * time.Hour

// sweepMCPJournal removes old finished requests and old forms. A request with
// an unknown outcome, and a file this computer cannot read, stays.
func (s *Server) sweepMCPJournal(ctx context.Context, now time.Time) (int, error) {
	root := filepath.Join(s.securityDir, "mcp-development")
	if _, err := os.Lstat(root); err != nil || s.appBus == nil {
		return 0, nil
	}
	runtime, err := s.getMCPDevelopmentRuntime()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, folder := range []string{"requests", "choices"} {
		entries, err := os.ReadDir(filepath.Join(root, folder))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return removed, err
			}
			if runtime.forgetOld(filepath.Join(root, folder, entry.Name()), folder == "requests", now) {
				removed++
			}
		}
	}
	return removed, nil
}

// sweepMCPWorkspaces removes workspaces nobody came back to and that hold no
// sources: every connection without a credential opens a new one.
func sweepMCPWorkspaces(ctx context.Context, dir string, builds *appbuild.Workspace, now time.Time) (int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var owners map[string]bool
	if builds != nil {
		if owners, err = builds.Owners(ctx); err != nil {
			return 0, err
		}
	}
	removed := 0
	for _, entry := range entries {
		owner, isRecord := strings.CutSuffix(entry.Name(), ".json")
		info, err := entry.Info()
		if err != nil || !isRecord || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < mcpJournalAge || owners["mcp/"+owner] {
			continue
		}
		if os.Remove(filepath.Join(dir, entry.Name())) == nil {
			removed++
		}
	}
	return removed, nil
}

func (runtime *mcpDevelopmentRuntime) forgetOld(path string, request bool, now time.Time) bool {
	key, isRecord := strings.CutSuffix(filepath.Base(path), ".json")
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	info, err := os.Lstat(path)
	if !isRecord || err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < mcpJournalAge || runtime.active[key] != nil {
		return false
	}
	raw, err := securematerial.Read(path, mcpDevelopmentRecordLimit)
	var record mcpDevelopmentRecord
	if err != nil || json.Unmarshal(raw, &record) != nil || request && record.State != "complete" && record.State != "awaiting_approval" {
		return false
	}
	return os.Remove(path) == nil
}

// dataMaintenance owns the cleanup goroutines of one server: the startup pass
// and the discards that follow conversation deletion. Shutdown cancels and
// joins them.
type dataMaintenance struct {
	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	closed   bool
	started  bool
	owners   map[string]bool
	draining bool
}

// spawn runs fn on a joined goroutine. The caller holds m.mu.
func (m *dataMaintenance) spawn(fn func(context.Context)) bool {
	if m.closed {
		return false
	}
	if m.ctx == nil {
		m.ctx, m.cancel = context.WithCancel(context.Background())
	}
	ctx := m.ctx
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		fn(ctx)
	}()
	return true
}

func (m *dataMaintenance) stop() {
	m.mu.Lock()
	m.closed = true
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *dataMaintenance) wait() { m.wg.Wait() }

// StartDataMaintenance starts the one startup cleanup pass: package snapshots
// that interrupted operations left behind and app-build package files that no
// reader needs any more. The host calls it only after its window is ready and
// any pending update was accepted, never on the way to the window.
func (s *Server) StartDataMaintenance() {
	if s == nil || s.securityDir == "" {
		return
	}
	s.maintenance.mu.Lock()
	defer s.maintenance.mu.Unlock()
	if !s.maintenance.started {
		s.maintenance.started = s.maintenance.spawn(s.runStartupDataMaintenance)
	}
}

func (s *Server) runStartupDataMaintenance(ctx context.Context) {
	now := time.Now()
	for dir, leftover := range map[string]*regexp.Regexp{"package-snapshots": packageSnapshotLeftover, "plexus/incoming": plexusPackageLeftover} {
		if removed, err := sweepPackageCopies(filepath.Join(s.securityDir, dir), leftover, now); err != nil {
			log.Printf("Cleanup of %s stopped: %v", dir, err)
		} else if removed > 0 {
			log.Printf("Cleanup of %s removed %d leftover files", dir, removed)
		}
	}
	if s.store != nil {
		if removed, err := s.sweepDeletedVersions(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("Cleanup of deleted versions stopped: %v", err)
		} else if removed > 0 {
			log.Printf("Cleanup removed %d deleted versions that were left on the disk", removed)
		}
	}
	if removed, err := s.sweepMCPJournal(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("MCP journal cleanup stopped: %v", err)
	} else if removed > 0 {
		log.Printf("MCP journal cleanup removed %d finished requests older than %d days", removed, mcpJournalAge/(24*time.Hour))
	}
	workspace, err := s.existingAppBuildWorkspace(ctx)
	if err == nil {
		if removed, sweepErr := sweepMCPWorkspaces(ctx, filepath.Join(s.securityDir, "mcp-workspaces"), workspace, now); sweepErr != nil && !errors.Is(sweepErr, context.Canceled) {
			log.Printf("MCP workspace cleanup stopped: %v", sweepErr)
		} else if removed > 0 {
			log.Printf("MCP workspace cleanup removed %d unused workspaces", removed)
		}
	}
	if err == nil && workspace != nil {
		var dropped int
		dropped, err = workspace.DropPackages(ctx, appbuild.PackageRetention{Now: now, ImportAge: importPackageMinAge, Archive: s.archivedPackages}, func(ref string, err error) {
			log.Printf("App build cleanup kept the package of %q: %v", ref, err)
		})
		if dropped > 0 {
			log.Printf("App build cleanup removed %d package files that nothing reads any more", dropped)
		}
		dropBuildLeftovers(ctx, workspace, now)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("App build cleanup stopped: %v", err)
	}
	// Internal service sessions from earlier versions move once to the sibling
	// archive folder beside the conversations directory.
	if conversations := s.conversations; conversations != nil {
		var closed *agent.Error
		if _, err := conversations.ArchiveInternalSessions(ctx); err != nil && !errors.Is(err, context.Canceled) && !(errors.As(err, &closed) && closed.Code == "closed") {
			log.Printf("Internal session archive stopped: %v", err)
		}
	}
}

func dropBuildLeftovers(ctx context.Context, workspace *appbuild.Workspace, now time.Time) {
	for _, clean := range []struct {
		what string
		run  func(context.Context, time.Time) (int, error)
	}{
		{"folders of interrupted builds", workspace.DropInterrupted},
		{"archives that no build used for a month", workspace.DropDownloads},
		{"container images that no build uses", workspace.DropImages},
		{"container builds with an unknown outcome", workspace.SettleContainerBuilds},
	} {
		if removed, err := clean.run(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("Cleanup of %s stopped: %v", clean.what, err)
		} else if removed > 0 {
			log.Printf("Cleanup removed %d %s", removed, clean.what)
		}
	}
}

// sweepDeletedVersions removes archived versions whose deletion was cut off
// after they had left the lists.
func (s *Server) sweepDeletedVersions(ctx context.Context) (removed int, err error) {
	root, err := os.OpenRoot(s.store.Root())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer root.Close()
	files := root.FS()
	products, err := fs.ReadDir(files, ".")
	if err != nil {
		return 0, err
	}
	for _, product := range products {
		if !product.IsDir() || !validModuleAlias(product.Name()) {
			continue
		}
		var leftovers []string
		for _, channel := range []string{"", qboxstore.ChannelStable, qboxstore.ChannelBeta, qboxstore.ChannelNightly} {
			folder := path.Join(product.Name(), channel)
			versions, _ := fs.ReadDir(files, folder)
			for _, version := range versions {
				if version.IsDir() && strings.HasPrefix(version.Name(), deletedVersionPrefix) {
					leftovers = append(leftovers, path.Join(folder, version.Name()))
				}
			}
		}
		if len(leftovers) == 0 {
			continue
		}
		_, release, err := s.moduleOps.acquire(ctx, product.Name())
		if err != nil {
			return removed, err
		}
		for _, leftover := range leftovers {
			if root.RemoveAll(filepath.FromSlash(leftover)) == nil {
				removed++
			}
		}
		release()
	}
	return removed, nil
}

// sweepPackageCopies removes per-operation package copies older than a day.
func sweepPackageCopies(dir string, leftover *regexp.Regexp, now time.Time) (int, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return 0, errors.New("package snapshot directory is not a real directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	names, err := directory.Readdirnames(-1)
	directory.Close()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, name := range names {
		if !leftover.MatchString(name) {
			continue
		}
		entry, err := root.Lstat(name)
		if err != nil || !entry.Mode().IsRegular() || now.Sub(entry.ModTime()) <= packageSnapshotMinAge {
			continue
		}
		// A copy still being served is open, which Windows refuses to delete
		// and POSIX unlinks without disturbing the open handle.
		if root.Remove(name) == nil {
			removed++
		}
	}
	return removed, nil
}

// existingAppBuildWorkspace opens the artifact store only when it exists.
func (s *Server) existingAppBuildWorkspace(ctx context.Context) (*appbuild.Workspace, error) {
	root := filepath.Join(s.securityDir, "app-builds")
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("app build storage is not a real directory")
	}
	return appbuild.OpenContext(ctx, root)
}

func (s *Server) archivedPackages(app string) ([]appbuild.ArchivedPackage, error) {
	if s.store == nil {
		return nil, nil
	}
	releases, err := s.store.ListReleases(app, false, "")
	if err != nil {
		return nil, err
	}
	archived := make([]appbuild.ArchivedPackage, 0, len(releases))
	for _, release := range releases {
		archived = append(archived, appbuild.ArchivedPackage{Version: release.Version, SHA256: release.Sha256})
	}
	return archived, nil
}

// packedCandidateArchived reports the condition under which the startup pass
// drops a packed candidate's package file.
func (s *Server) packedCandidateArchived(artifact appbuild.Artifact) bool {
	archived, err := s.archivedPackages(artifact.Binding.App)
	return err == nil && appbuild.PackageArchived(artifact, archived)
}

// errVersionArchived is the installer's own rejection of an archived version.
func errVersionArchived(version string) error {
	return fmt.Errorf("version %q is already archived; build with an unused version", version)
}

// discardConversationArtifacts removes the build artifacts and refs that a
// deleted conversation owned. Deletions queue up and one worker drains them,
// so deleting all history costs one pass over the store per batch.
func (s *Server) discardConversationArtifacts(owner string) {
	if s == nil || s.securityDir == "" || owner == "" {
		return
	}
	m := &s.maintenance
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owners == nil {
		m.owners = map[string]bool{}
	}
	m.owners[owner] = true
	if !m.draining {
		m.draining = m.spawn(s.drainDiscardedOwners)
	}
}

func (s *Server) drainDiscardedOwners(ctx context.Context) {
	m := &s.maintenance
	for {
		m.mu.Lock()
		owners := m.owners
		m.owners = nil
		if len(owners) == 0 || ctx.Err() != nil {
			m.draining = false
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		workspace, err := s.existingAppBuildWorkspace(ctx)
		if err == nil && workspace != nil {
			var discarded int
			discarded, err = workspace.DiscardOwners(ctx, owners, func(ref string, err error) {
				log.Printf("Build artifact %q of a deleted conversation was kept: %v", ref, err)
			})
			if discarded > 0 {
				log.Printf("Discarded %d build artifacts of deleted conversations", discarded)
				dropBuildLeftovers(ctx, workspace, time.Now())
			}
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("Build artifacts of deleted conversations were kept: %v", err)
		}
	}
}
