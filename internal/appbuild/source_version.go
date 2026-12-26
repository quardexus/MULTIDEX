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
	"reflect"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/installer"
	"github.com/quardexus/multidex/internal/securematerial"
	"github.com/quardexus/multidex/internal/sourcegit"
	"github.com/quardexus/multidex/internal/stackmanager"
)

// The commit binds payload and permissions to the original immutable artifact.
// Packaging/signing changes State and Signature, not the source identity.
func sourceMessage(a Artifact) string {
	raw, _ := json.Marshal(struct {
		Ref, Owner, Parent   string
		Binding              Binding
		Manifest             installer.Manifest
		Files                []File
		Modes                map[string]uint32
		RequiresAuthoredIcon bool                    `json:"RequiresAuthoredIcon,omitempty"`
		BuildSpec            *stackmanager.BuildSpec `json:"BuildSpec,omitempty"`
	}{a.Ref, a.Owner, a.ParentRef, a.Binding, a.Manifest, a.Files, a.Source.Modes, a.RequiresAuthoredIcon, a.BuildSpec})
	return "Multidex source " + a.Ref + "\n\nRecord-SHA256: " + digestBytes(raw) + "\n"
}

func verifySource(ctx context.Context, a Artifact) error {
	if a.Source == nil {
		files, err := scanArtifactTree(ctx, a)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && a.legacyWorkspace != nil {
				fresh, reloadErr := refreshLegacySource(ctx, a)
				if reloadErr != nil {
					return reloadErr
				}
				return verifySource(ctx, fresh)
			}
			return err
		}
		if !reflect.DeepEqual(files, a.Files) {
			return fmt.Errorf("source tree changed after capture")
		}
		return nil
	}
	for _, f := range a.Files {
		if f.Role == containerImageRole {
			name, err := containerSourcePath(ctx, a, f)
			if err != nil {
				return err
			}
			if err := verifyContainerPath(ctx, name, f); err != nil {
				return err
			}
			continue
		}
		if _, err := verifiedFile(ctx, a, f); err != nil {
			return err
		}
	}
	return checkContext(ctx)
}

func (w *Workspace) attachSource(ctx context.Context, a *Artifact) error {
	if a.Source == nil || len(a.Source.Modes) != len(a.Files) {
		return fmt.Errorf("invalid source commit metadata")
	}
	tree, _, message, err := w.sources.ReadCommit(ctx, a.Source.Commit)
	if err != nil {
		return fmt.Errorf("read source commit: %w", err)
	}
	if message != sourceMessage(*a) {
		return fmt.Errorf("source commit does not match artifact metadata")
	}
	files := make(map[string]sourceFile, len(a.Files))
	entriesSeen := 0
	var walk func(string, string, int) error
	walk = func(id, prefix string, depth int) error {
		if depth > installer.MaxArchiveEntries {
			return fmt.Errorf("source tree is too deep")
		}
		entries, err := w.sources.ReadTree(ctx, id)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			entriesSeen++
			if entriesSeen > installer.MaxArchiveEntries {
				return fmt.Errorf("source tree has too many entries")
			}
			name := prefix + entry.Name
			if err := validPath(name); err != nil {
				return err
			}
			if entry.Dir {
				if err := walk(entry.Hash, name+"/", depth+1); err != nil {
					return err
				}
				continue
			}
			f, ok := fileByPath(*a, name)
			mode, hasMode := a.Source.Modes[name]
			if !ok || !hasMode || mode > 0777 || (mode&0111 != 0) != entry.Executable {
				return fmt.Errorf("source tree differs from its file index: %s", name)
			}
			if _, exists := files[f.Path]; exists {
				return fmt.Errorf("duplicate source tree path")
			}
			files[f.Path] = sourceFile{hash: entry.Hash, mode: os.FileMode(mode)}
		}
		return nil
	}
	if err := walk(tree, "", 0); err != nil {
		return fmt.Errorf("read source tree: %w", err)
	}
	if len(files) != len(a.Files) {
		return fmt.Errorf("source tree is incomplete")
	}
	a.sourceStore, a.sourceFiles = w.sources, files
	a.containerRoot = filepath.Join(w.root, containerImagesDirectory)
	return nil
}

type sourceTreeNode struct {
	files map[string]sourcegit.Entry
	dirs  map[string]*sourceTreeNode
}

func (n *sourceTreeNode) insert(name string, entry sourcegit.Entry) error {
	first, rest, nested := strings.Cut(name, "/")
	if n.files == nil {
		n.files, n.dirs = map[string]sourcegit.Entry{}, map[string]*sourceTreeNode{}
	}
	if nested {
		if _, ok := n.files[first]; ok {
			return fmt.Errorf("source file/directory collision")
		}
		if n.dirs[first] == nil {
			n.dirs[first] = &sourceTreeNode{}
		}
		return n.dirs[first].insert(rest, entry)
	}
	if _, ok := n.dirs[first]; ok {
		return fmt.Errorf("source file/directory collision")
	}
	entry.Name = first
	n.files[first] = entry
	return nil
}

func (n *sourceTreeNode) save(ctx context.Context, store *sourcegit.Store) (string, error) {
	entries := make([]sourcegit.Entry, 0, len(n.files)+len(n.dirs))
	for _, entry := range n.files {
		entries = append(entries, entry)
	}
	for name, dir := range n.dirs {
		id, err := dir.save(ctx, store)
		if err != nil {
			return "", err
		}
		entries = append(entries, sourcegit.Entry{Name: name, Hash: id, Dir: true})
	}
	return store.PutTree(ctx, entries)
}

func (w *Workspace) captureSource(ctx context.Context, a *Artifact, parent string) error {
	files, err := scanArtifactTree(ctx, *a)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(files, a.Files) {
		return fmt.Errorf("source tree changed after capture")
	}
	version := &sourceVersion{Modes: make(map[string]uint32, len(a.Files))}
	root := &sourceTreeNode{}
	// The working copy is locked by the caller. Legacy migration instead owns
	// the global migration lock and never mutates a live working copy.
	for _, f := range a.Files {
		var raw []byte
		var err error
		if f.Role == containerImageRole {
			raw, err = w.captureContainerImage(ctx, *a, f)
		} else {
			raw, err = verifiedFile(ctx, Artifact{TreeDir: a.TreeDir}, f)
		}
		if err != nil {
			return err
		}
		info, err := os.Lstat(filepath.Join(a.TreeDir, filepath.FromSlash(f.Path)))
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("source permissions unavailable: %s", f.Path)
		}
		id, err := w.sources.PutBlob(ctx, raw)
		if err != nil {
			return err
		}
		version.Modes[f.Path] = uint32(info.Mode().Perm())
		if err := root.insert(f.Path, sourcegit.Entry{Hash: id, Executable: info.Mode().Perm()&0111 != 0}); err != nil {
			return err
		}
	}
	tree, err := root.save(ctx, w.sources)
	if err != nil {
		return err
	}
	a.Source = version
	id, err := w.sources.PutCommit(ctx, tree, parent, sourceMessage(*a))
	if err != nil {
		return err
	}
	a.Source.Commit = id
	if err := w.attachSource(ctx, a); err != nil {
		return err
	}
	if err := verifySource(ctx, *a); err != nil {
		return err
	}
	return w.sources.SetRef(ctx, a.Ref, id)
}

func (w *Workspace) persistSource(ctx context.Context, a *Artifact) error {
	release, err := w.sources.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	parent, err := w.sourceParentLocked(ctx, *a, map[string]bool{a.Ref: true})
	if err != nil {
		return err
	}
	if err := w.captureSource(ctx, a, parent); err != nil {
		return err
	}
	_, err = w.saveStatus(ctx, *a)
	return err
}

func (w *Workspace) sourceParentLocked(ctx context.Context, a Artifact, seen map[string]bool) (string, error) {
	if a.ParentRef == "" {
		return "", nil
	}
	if seen[a.ParentRef] || len(seen) >= 4096 {
		return "", fmt.Errorf("source ancestry contains a cycle or is too deep")
	}
	parent, err := w.loadRecord(ctx, a.Owner, a.ParentRef)
	// A source snapshot remains self-contained if an old parent was discarded.
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if parent.Binding != a.Binding {
		return "", fmt.Errorf("source ancestry has a different app binding")
	}
	if parent.Source == nil {
		seen[parent.Ref] = true
		parent, err = w.migrateLocked(ctx, parent, seen)
		if err != nil {
			return "", err
		}
	} else if err := w.attachSource(ctx, &parent); err != nil {
		return "", err
	}
	return parent.Source.Commit, nil
}

func (w *Workspace) migrateLocked(ctx context.Context, a Artifact, seen map[string]bool) (Artifact, error) {
	if a.Source != nil {
		if err := w.attachSource(ctx, &a); err != nil {
			return Artifact{}, err
		}
		// Re-publish and sync before retrying cleanup left by an interrupted
		// migration. A successful readback alone cannot authorize deletion.
		if _, err := os.Lstat(filepath.Join(w.root, a.Ref, "tree")); err == nil {
			if err := verifySource(ctx, a); err != nil {
				return Artifact{}, err
			}
			durable, err := w.saveStatus(ctx, a)
			if err != nil {
				return Artifact{}, err
			}
			if durable {
				w.cleanupLegacyTree(a)
			}
		}
		a.TreeDir = ""
		return a, nil
	}
	parent, err := w.sourceParentLocked(ctx, a, seen)
	if err != nil {
		return Artifact{}, err
	}
	if err := w.captureSource(ctx, &a, parent); err != nil {
		return Artifact{}, err
	}
	durable, err := w.saveStatus(ctx, a)
	if err != nil {
		return Artifact{}, err
	}
	if durable {
		w.cleanupLegacyTree(a)
	}
	a.TreeDir = ""
	return a, nil
}

func (w *Workspace) loadLegacy(ctx context.Context, legacy Artifact) (Artifact, error) {
	release, err := w.sources.Lock(ctx)
	if err != nil {
		return Artifact{}, err
	}
	defer release()
	a, err := w.loadRecord(ctx, legacy.Owner, legacy.Ref)
	if err != nil {
		return Artifact{}, err
	}
	migrated, err := w.migrateLocked(ctx, a, map[string]bool{a.Ref: true})
	if err == nil {
		return migrated, nil
	}
	if checkContext(ctx) != nil {
		return Artifact{}, ctx.Err()
	}
	// Disk-full/unavailable persistence must not hide an intact old source. The
	// sweep will report and retry it later; corrupt payloads still fail closed.
	if a.Source == nil && verifySource(ctx, a) == nil {
		a.legacyWorkspace = w
		return a, nil
	}
	return Artifact{}, err
}

// A failed migration may return an intact legacy reader. Another process can
// subsequently finish migration and remove that directory; retry only against
// the very same immutable snapshot, never a newer application version.
func refreshLegacySource(ctx context.Context, a Artifact) (Artifact, error) {
	if a.legacyWorkspace == nil {
		return Artifact{}, fmt.Errorf("legacy source is unavailable")
	}
	fresh, err := a.legacyWorkspace.Load(ctx, a.Owner, a.Ref)
	if err != nil {
		return Artifact{}, err
	}
	if fresh.Source == nil || fresh.Binding != a.Binding || !sameManifest(fresh.Manifest, a.Manifest) || !reflect.DeepEqual(fresh.Files, a.Files) {
		return Artifact{}, fmt.Errorf("legacy source changed during migration")
	}
	return fresh, nil
}

func (w *Workspace) cleanupLegacyTree(a Artifact) {
	if !refPattern.MatchString(a.Ref) || a.Source == nil {
		return
	}
	dir := filepath.Join(w.root, a.Ref)
	if realDirectory(w.root) != nil || realDirectory(dir) != nil {
		return
	}
	tree := filepath.Join(dir, "tree")
	if realDirectory(tree) != nil {
		return
	}
	// This is a derived, validated child of this artifact, never a supplied path.
	_ = os.RemoveAll(tree)
	_ = securematerial.SyncDirectory(dir)
}

// Migrate runs one bounded, cancellable pass. An invalid old record cannot
// prevent other applications from moving to the shared source history.
func (w *Workspace) Migrate(ctx context.Context, onError func(string, error)) error {
	entries, err := os.ReadDir(w.root)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if err := checkContext(ctx); err != nil {
			return err
		}
		ref := entry.Name()
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !refPattern.MatchString(ref) {
			continue
		}
		path := filepath.Join(w.root, ref, "record.json")
		raw, err := readRegular(ctx, path, maxRecordBytes)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var record savedArtifact
		if err == nil {
			err = json.Unmarshal(raw, &record)
		}
		if err == nil && record.Source != nil {
			// Only an interrupted cleanup leaves the old tree beside a migrated record.
			if _, treeErr := os.Lstat(filepath.Join(w.root, ref, "tree")); errors.Is(treeErr, os.ErrNotExist) {
				continue
			}
		}
		if err == nil {
			var release func()
			release, err = w.sources.Lock(ctx)
			if err == nil {
				a, loadErr := w.loadRecord(ctx, record.Owner, ref)
				if loadErr == nil {
					_, loadErr = w.migrateLocked(ctx, a, map[string]bool{ref: true})
				}
				err = loadErr
				release()
			}
		}
		if err != nil && onError != nil {
			onError(ref, err)
		}
	}
	return checkContext(ctx)
}

// ReadBytes is used by host integration and exact-byte verification, including
// binary assets. Agent-facing sources.read retains its UTF-8 window contract.
func (w *Workspace) ReadBytes(ctx context.Context, owner, ref, path string) ([]byte, error) {
	a, err := w.Load(ctx, owner, ref)
	if err != nil {
		return nil, err
	}
	if err := validPath(path); err != nil {
		return nil, err
	}
	f, ok := fileByPath(a, path)
	if !ok {
		return nil, fmt.Errorf("source file not found: %s", path)
	}
	return verifiedFile(ctx, a, f)
}
