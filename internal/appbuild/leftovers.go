// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/dexus/dockerclient"
)

const (
	worktreesDirectory       = "worktrees"
	downloadsDirectory       = "downloads"
	containerImagesDirectory = "container-images"
	containerBuildsDirectory = "container-builds"
	dependencyScratchPrefix  = ".dependencies-"
	// No build runs for a day, and no artifact waits a day for its record.
	buildLeftoverAge = 24 * time.Hour
	// Downloaded archives, and receipts whose Docker does not come back.
	buildCacheAge = 30 * 24 * time.Hour
)

var reservedDirectories = map[string]bool{worktreesDirectory: true, downloadsDirectory: true, containerImagesDirectory: true, containerBuildsDirectory: true}

// artifactRefs lists the folders of artifacts. published is false for one whose
// record was never written.
func (w *Workspace) artifactRefs(visit func(ref string, folder os.DirEntry, published bool) error) error {
	entries, err := os.ReadDir(w.root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		ref := entry.Name()
		if !entry.IsDir() || entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 || reservedDirectories[ref] || !refPattern.MatchString(ref) {
			continue
		}
		_, err := os.Lstat(filepath.Join(w.root, ref, "record.json"))
		if err := visit(ref, entry, !errors.Is(err, os.ErrNotExist)); err != nil {
			return err
		}
	}
	return nil
}

// DropInterrupted removes what builds left that a crash or a power cut ended.
func (w *Workspace) DropInterrupted(ctx context.Context, now time.Time) (int, error) {
	var leftovers []string
	old := func(path string) bool {
		info, err := os.Lstat(path)
		return err == nil && info.IsDir() && info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 && now.Sub(info.ModTime()) >= buildLeftoverAge
	}
	err := w.artifactRefs(func(ref string, _ os.DirEntry, published bool) error {
		folder := filepath.Join(w.root, ref)
		if !published {
			leftovers = append(leftovers, folder)
			return checkContext(ctx)
		}
		inside, err := os.ReadDir(folder)
		if err != nil {
			return err
		}
		for _, entry := range inside {
			if name := entry.Name(); name == "extract" || strings.HasPrefix(name, "verify-") || strings.HasPrefix(name, "package-") {
				leftovers = append(leftovers, filepath.Join(folder, name))
			}
		}
		return checkContext(ctx)
	})
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(w.root)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), dependencyScratchPrefix) {
			leftovers = append(leftovers, filepath.Join(w.root, entry.Name()))
		}
	}
	removed := 0
	for _, path := range leftovers {
		if err := checkContext(ctx); err != nil {
			return removed, err
		}
		if !old(path) {
			continue
		}
		if err := removeScratch(path); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// DropDownloads removes archives that no build used for a month.
func (w *Workspace) DropDownloads(ctx context.Context, now time.Time) (int, error) {
	dir := filepath.Join(w.root, downloadsDirectory)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return removed, err
		}
		age := buildCacheAge
		if !hashPattern.MatchString(entry.Name()) {
			age = buildLeftoverAge // an unfinished download, or an address that is asked again
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < age {
			continue
		}
		if os.Remove(filepath.Join(dir, entry.Name())) == nil {
			removed++
		}
	}
	return removed, nil
}

var newContainerBuildClient = func(environment dockerclient.Environment) (containerBuildClient, error) {
	return dockerclient.New(environment)
}

// DropImages removes the container images that no artifact names any more: those
// of earlier builds and of deleted conversations.
func (w *Workspace) DropImages(ctx context.Context, now time.Time) (int, error) {
	dir := filepath.Join(w.root, containerImagesDirectory)
	images, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) || err == nil && len(images) == 0 {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if err := realDirectory(dir); err != nil {
		return 0, err
	}
	named, err := w.namedImages(ctx)
	if err != nil {
		return 0, err
	}
	dropped := 0
	for _, image := range images {
		if err := checkContext(ctx); err != nil {
			return dropped, err
		}
		name := image.Name()
		if named[name] || !hashPattern.MatchString(name) && !strings.HasPrefix(name, ".image-") {
			continue
		}
		removed, err := w.dropImage(ctx, dir, name, now)
		if err != nil {
			return dropped, err
		}
		if removed {
			dropped++
		}
	}
	return dropped, nil
}

func (w *Workspace) dropImage(ctx context.Context, dir, name string, now time.Time) (bool, error) {
	release, err := w.sources.LockNamed(ctx, "image-"+strings.TrimPrefix(name, "."))
	if err != nil {
		return false, err
	}
	defer release()
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < buildLeftoverAge {
		return false, nil
	}
	return true, os.Remove(path)
}

// namedImages lists the images of every record. One that cannot be read leaves
// all of them.
func (w *Workspace) namedImages(ctx context.Context) (map[string]bool, error) {
	named := map[string]bool{}
	err := w.eachRecord(ctx, func(record savedArtifact) {
		for _, file := range record.Files {
			if file.Role == containerImageRole {
				named[file.SHA256] = true
			}
		}
	})
	return named, err
}

// eachRecord fails on the first record that cannot be read.
func (w *Workspace) eachRecord(ctx context.Context, visit func(savedArtifact)) error {
	return w.artifactRefs(func(ref string, _ os.DirEntry, published bool) error {
		if err := checkContext(ctx); err != nil || !published {
			return err
		}
		record, ok := w.peekRecord(ctx, ref)
		if !ok {
			return fmt.Errorf("the record of %q cannot be read", ref)
		}
		visit(record)
		return nil
	})
}

// SettleContainerBuilds ends the builds whose outcome stayed unknown. A day later
// none of them can still run: what they left in Docker goes with the receipt.
func (w *Workspace) SettleContainerBuilds(ctx context.Context, now time.Time) (int, error) {
	root := filepath.Join(w.root, containerBuildsDirectory)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	settled, silent := 0, map[string]bool{}
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return settled, err
		}
		info, err := entry.Info()
		if err != nil || !entry.IsDir() || !containerOperationPattern.MatchString(entry.Name()) || now.Sub(info.ModTime()) < buildLeftoverAge {
			continue
		}
		journal, err := openContainerBuildJournal(root, entry.Name())
		over := now.Sub(info.ModTime()) >= buildCacheAge
		if err == nil && !silent[journal.record.Environment.DaemonID] {
			if err = removeUnknownImage(ctx, journal); err != nil {
				silent[journal.record.Environment.DaemonID] = true
			}
		} else if err == nil {
			err = errors.New("the daemon does not answer")
		}
		if err != nil && !over {
			continue
		}
		if err := (&containerBuildJournal{dir: filepath.Join(root, entry.Name())}).removeSettled(); err != nil {
			return settled, err
		}
		settled++
	}
	return settled, nil
}

func removeUnknownImage(ctx context.Context, journal *containerBuildJournal) error {
	client, err := newContainerBuildClient(journal.record.Environment)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	image, err := containerBuildImage(ctx, client, journal.record.OperationID)
	if err != nil || image == "" {
		return err
	}
	_, err = client.Run(ctx, "image", "rm", image)
	return err
}

// containerBuildImage asks Docker for the image that a build has made.
func containerBuildImage(ctx context.Context, client containerBuildClient, operation string) (string, error) {
	result, err := client.Run(ctx, "image", "ls", "--no-trunc", "--filter", "label="+containerBuildLabel+"="+operation, "--format", "{{.ID}}")
	if err != nil {
		return "", err
	}
	if len(result.Stdout) > 4096 {
		return "", errors.New("container image reconciliation response exceeds bounds")
	}
	found := ""
	for _, id := range strings.Fields(string(result.Stdout)) {
		if !dockerclient.ImageIDPattern.MatchString(id) {
			return "", errors.New("invalid reconciliation image ID")
		}
		if found != "" && found != id {
			return "", errors.New("multiple images match the same build operation; outcome remains unknown")
		}
		found = id
	}
	return found, nil
}
