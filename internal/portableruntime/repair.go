// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package portableruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PrivateStatePolicyVersion names the access policy RepairPrivateState
// enforces on existing entries: the private principals, their rights, the
// inheritance shape and the trees it covers. Bump it whenever any of these
// change; the next launch then checks every existing entry once more.
const PrivateStatePolicyVersion = 1

const (
	privateRepairStampName     = "private-acl-repair.json"
	privateRepairStampSchema   = 1
	privateRepairStampMaxBytes = 64 << 10
	// One pass is bounded; a pass that runs out stops at a checkpoint and the
	// next launch continues from it.
	privateRepairPassDuration    = 3 * time.Minute
	privateRepairCheckpointEvery = 4096
	privateRepairCheckpointAfter = 5 * time.Second
)

// errPrivateEntryIsLink reports that an entry is a reparse point. Links are
// never followed and never rewritten.
var errPrivateEntryIsLink = errors.New("private entry is a link or reparse point")

var errPrivateRepairBudget = errors.New("private-state repair pass budget exhausted")

// privateEntryFunc checks one existing entry and rewrites its access when it
// grants anyone outside the boundary. It reports whether it wrote.
type privateEntryFunc func(path string) (repaired bool, err error)

type privateRepairOptions struct {
	policy      int
	identity    string
	repairEntry privateEntryFunc
	// passDuration and passEntries bound one pass; passEntries 0 sets no
	// entry limit.
	passDuration    time.Duration
	passEntries     int
	checkpointEvery int
	checkpointAfter time.Duration
	now             func() time.Time
}

// PrivateRepairResult reports one call of RepairPrivateState.
type PrivateRepairResult struct {
	// Current means the stamp already covers this policy version and user, or
	// the platform has nothing to repair: nothing was walked.
	Current bool
	// Complete means this pass reached the end of every tree and wrote the
	// stamp.
	Complete bool
	// Exhausted means the pass budget ended this pass at a checkpoint; the
	// next launch continues from there.
	Exhausted bool
	// Visited counts the entries this pass looked at, Repaired the ones whose
	// access it rewrote, Failed the ones it could not check or rewrite, Links
	// the reparse points it left alone.
	Visited, Repaired, Failed, Links int
	// FirstFailure names the first entry that failed in this pass.
	FirstFailure string
}

type privateRepairStamp struct {
	Schema   int    `json:"schema"`
	Policy   int    `json:"policy"`
	Identity string `json:"identity"`
	Complete bool   `json:"complete"`
	// Tree and Cursor locate the last entry an unfinished pass handled; Cursor
	// is its slash-separated path below the tree root.
	Tree    string `json:"tree,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
	Updated string `json:"updated"`
}

type privateTree struct {
	name, path string
}

// privateRepairTrees lists the trees the boundary covers, in walk order. Apps
// is left out: installed payloads have their own execution and sharing
// contracts. The private roots under Runtime (dexus, temp, logs and the rest)
// are walked as part of it.
func privateRepairTrees(layout Layout) []privateTree {
	return []privateTree{
		{name: "security", path: layout.Security},
		{name: "runtime", path: layout.Runtime},
		{name: "session", path: layout.Sessions},
		{name: "webview2", path: layout.WebView},
	}
}

func privateRepairStampPath(layout Layout) string {
	return filepath.Join(layout.Runtime, privateRepairStampName)
}

// RepairPrivateState checks every existing entry of the private trees once
// per installation, user and PrivateStatePolicyVersion, and rewrites the
// access of each entry that grants anyone outside the boundary. A stamp in
// the runtime directory records completion; while it matches, the call
// returns without reading the trees. Prepare and the other root checks remove
// the stamp when they have to rewrite a root, so data that was copied in or
// tampered with is checked once more.
//
// A pass is bounded in time and stops when ctx ends. It keeps its position in
// the stamp, and the next call continues from there, also after a crash. Call
// it only from the process that owns the installation, in the background once
// its window (or headless readiness) is up. New entries do not depend on it:
// they inherit the boundary from their protected root.
//
// On Unix the 0700 mode of each root, which Prepare sets, is the whole
// boundary; the call returns at once with Current set and writes nothing.
func RepairPrivateState(ctx context.Context, layout Layout) (PrivateRepairResult, error) {
	identity, repairEntry, err := newPrivateEntryRepairer()
	if err != nil {
		return PrivateRepairResult{}, err
	}
	if repairEntry == nil {
		return PrivateRepairResult{Current: true}, nil
	}
	return repairPrivateState(ctx, layout, privateRepairOptions{
		policy:          PrivateStatePolicyVersion,
		identity:        identity,
		repairEntry:     repairEntry,
		passDuration:    privateRepairPassDuration,
		checkpointEvery: privateRepairCheckpointEvery,
		checkpointAfter: privateRepairCheckpointAfter,
		now:             time.Now,
	})
}

func repairPrivateState(ctx context.Context, layout Layout, options privateRepairOptions) (PrivateRepairResult, error) {
	trees := privateRepairTrees(layout)
	for _, tree := range trees {
		if strings.TrimSpace(tree.path) == "" || !filepath.IsAbs(tree.path) {
			return PrivateRepairResult{}, errors.New("private-state trees must be non-empty and absolute")
		}
	}
	if options.checkpointEvery < 1 {
		options.checkpointEvery = 1
	}
	stampPath := privateRepairStampPath(layout)
	previous := readPrivateRepairStamp(stampPath)
	sameRun := previous != nil && previous.Schema == privateRepairStampSchema &&
		previous.Policy == options.policy && previous.Identity == options.identity
	if sameRun && previous.Complete {
		return PrivateRepairResult{Current: true}, nil
	}

	walker := &privateRepairWalker{
		ctx:            ctx,
		options:        options,
		stampPath:      stampPath,
		deadline:       options.now().Add(options.passDuration),
		lastCheckpoint: options.now(),
	}
	// An unknown tree or a damaged cursor restarts the walk from the first
	// tree, which is always safe.
	first, resume := 0, []string(nil)
	if sameRun {
		for index, tree := range trees {
			if parts, valid := splitPrivateCursor(previous.Cursor); tree.name == previous.Tree && valid {
				first, resume = index, parts
			}
		}
	}
	for index := first; index < len(trees); index++ {
		walker.tree, walker.cursor = trees[index].name, nil
		treeResume := []string(nil)
		if index == first {
			walker.cursor, treeResume = resume, resume
		}
		if err := walker.walkTree(trees[index].path, treeResume); err != nil {
			checkpointErr := walker.checkpoint()
			if errors.Is(err, errPrivateRepairBudget) {
				walker.result.Exhausted = true
				return walker.result, checkpointErr
			}
			return walker.result, errors.Join(err, checkpointErr)
		}
	}
	if err := writePrivateRepairStamp(stampPath, privateRepairStamp{
		Schema:   privateRepairStampSchema,
		Policy:   options.policy,
		Identity: options.identity,
		Complete: true,
		Updated:  options.now().UTC().Format(time.RFC3339),
	}); err != nil {
		return walker.result, fmt.Errorf("record private-state repair: %w", err)
	}
	walker.result.Complete = true
	return walker.result, nil
}

type privateRepairWalker struct {
	ctx             context.Context
	options         privateRepairOptions
	stampPath       string
	deadline        time.Time
	lastCheckpoint  time.Time
	sinceCheckpoint int
	tree            string
	cursor          []string
	result          PrivateRepairResult
}

func (w *privateRepairWalker) walkTree(root string, resume []string) error {
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		w.fail(root, err)
		return nil
	}
	if privateEntryIsLink(info) {
		w.result.Links++
		return nil
	}
	if !info.IsDir() {
		w.fail(root, errors.New("private tree root is not a directory"))
		return nil
	}
	return w.walkDirectory(root, nil, resume)
}

// walkDirectory visits the entries of one directory in name order, each
// before its children, the order a checkpoint cursor is measured in. resume
// holds the rest of the cursor below this directory: names before it were
// finished by an earlier pass, the name on it was handled but its children
// may not have been.
func (w *privateRepairWalker) walkDirectory(directory string, relative, resume []string) error {
	// ReadDir sorts by name and returns what it read before an error.
	entries, err := os.ReadDir(directory)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.fail(directory, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		child := filepath.Join(directory, name)
		if w.ownFile(directory, name) {
			continue
		}
		childRelative := append(relative[:len(relative):len(relative)], name)
		if len(resume) > 0 {
			if name < resume[0] {
				continue
			}
			if name == resume[0] {
				if privateEntryDescends(entry) {
					if err := w.walkDirectory(child, childRelative, resume[1:]); err != nil {
						return err
					}
				}
				continue
			}
			resume = nil
		}
		descend, err := w.visit(child, childRelative, entry)
		if err != nil {
			return err
		}
		if descend {
			if err := w.walkDirectory(child, childRelative, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *privateRepairWalker) visit(path string, relative []string, entry fs.DirEntry) (bool, error) {
	if err := w.ctx.Err(); err != nil {
		return false, err
	}
	if (w.options.passEntries > 0 && w.result.Visited >= w.options.passEntries) || !w.options.now().Before(w.deadline) {
		return false, errPrivateRepairBudget
	}
	w.result.Visited++
	descend := w.handle(path, entry)
	w.advance(relative)
	return descend, nil
}

// handle checks one entry and reports whether the walk descends into it.
func (w *privateRepairWalker) handle(path string, entry fs.DirEntry) bool {
	info, err := entry.Info()
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			w.fail(path, err)
		}
		return false
	}
	if privateEntryIsLink(info) {
		w.result.Links++
		return false
	}
	repaired, err := w.options.repairEntry(path)
	switch {
	case err == nil:
		if repaired {
			w.result.Repaired++
		}
	case errors.Is(err, errPrivateEntryIsLink):
		w.result.Links++
		return false
	case errors.Is(err, fs.ErrNotExist):
		return false
	default:
		// An entry that cannot be checked is reported, never retried at every
		// launch: the walk continues and still completes.
		w.fail(path, err)
	}
	return info.IsDir()
}

// advance records the entry just handled. Checkpoints are written only here
// and when a pass stops, never while a crash unwinds, so after a crash the
// stamp holds the last checkpoint and the next pass re-checks only what
// followed it.
func (w *privateRepairWalker) advance(relative []string) {
	w.cursor = relative
	w.sinceCheckpoint++
	if w.sinceCheckpoint >= w.options.checkpointEvery || w.options.now().Sub(w.lastCheckpoint) >= w.options.checkpointAfter {
		// A lost checkpoint only means re-checking a few entries next time.
		_ = w.checkpoint()
	}
}

func (w *privateRepairWalker) checkpoint() error {
	w.sinceCheckpoint = 0
	w.lastCheckpoint = w.options.now()
	return writePrivateRepairStamp(w.stampPath, privateRepairStamp{
		Schema:   privateRepairStampSchema,
		Policy:   w.options.policy,
		Identity: w.options.identity,
		Tree:     w.tree,
		Cursor:   strings.Join(w.cursor, "/"),
		Updated:  w.lastCheckpoint.UTC().Format(time.RFC3339),
	})
}

// ownFile reports the stamp and its staged copies, which the walk writes
// itself while it lists the runtime directory.
func (w *privateRepairWalker) ownFile(directory, name string) bool {
	return strings.HasPrefix(name, privateRepairStampName) && filepath.Clean(directory) == filepath.Dir(w.stampPath)
}

func (w *privateRepairWalker) fail(path string, err error) {
	w.result.Failed++
	if w.result.FirstFailure == "" {
		w.result.FirstFailure = fmt.Sprintf("%s: %v", path, err)
	}
}

func privateEntryIsLink(info fs.FileInfo) bool {
	return info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 || isPortableReparsePoint(info)
}

func privateEntryDescends(entry fs.DirEntry) bool {
	info, err := entry.Info()
	return err == nil && info.IsDir() && !privateEntryIsLink(info)
}

func splitPrivateCursor(cursor string) ([]string, bool) {
	if cursor == "" {
		return nil, true
	}
	parts := strings.Split(cursor, "/")
	for _, part := range parts {
		// Cursor names are only compared with listed names, never opened.
		if part == "" || part == "." || part == ".." {
			return nil, false
		}
	}
	return parts, true
}

// readPrivateRepairStamp returns nil for a missing, oversized or unreadable
// stamp: the repair then starts from the beginning, which is always safe.
func readPrivateRepairStamp(path string) *privateRepairStamp {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > privateRepairStampMaxBytes {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, privateRepairStampMaxBytes+1))
	if err != nil || len(raw) > privateRepairStampMaxBytes {
		return nil
	}
	var stamp privateRepairStamp
	if err := json.Unmarshal(raw, &stamp); err != nil {
		return nil
	}
	return &stamp
}

func writePrivateRepairStamp(path string, stamp privateRepairStamp) error {
	raw, err := json.Marshal(stamp)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), privateRepairStampName+".*.tmp")
	if err != nil {
		return err
	}
	staged := file.Name()
	_, writeErr := file.Write(append(raw, '\n'))
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = os.Remove(staged)
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		_ = os.Remove(staged)
		return err
	}
	return nil
}

// invalidatePrivateStateRepair makes the next RepairPrivateState pass walk
// every tree again. Losing the stamp only costs one more pass.
func invalidatePrivateStateRepair(layout Layout) {
	if strings.TrimSpace(layout.Runtime) == "" {
		return
	}
	_ = os.Remove(privateRepairStampPath(layout))
}
