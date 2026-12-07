// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// Unreferenced generation directories (a crash before publication, an
	// interrupted deleter) are swept once they are this old; sweeps repeat
	// this often.
	memoryGenerationSweepAge = time.Hour
	// The first sweep of a store runs this long after its first commit in
	// the process, off the commit path.
	memoryGenerationSweepDelay = time.Minute
)

// memoryCommitPins names receipts that unfinished or not durably saved
// operations still need: the key of a prepared commit, which ResolveCommit
// looks up after a restart, and the generations their refs were read from.
type memoryCommitPins struct {
	keys        map[string]bool
	generations map[string]bool
}

// retainMemoryRequests forgets the receipts that no rule keeps and returns the
// generations they owned. A receipt is kept while its generation is the
// published one or its note snapshot, while it changed notes, while it is
// pinned, or while it is among its dialog's memoryReceiptsPerDialog newest.
// Forgetting cannot apply a request twice: the commit advanced its dialog
// revision, so a retry of a forgotten request is a conflict. state is the next
// published state, with its new receipt and note snapshot already set.
func retainMemoryRequests(state *memoryState, pins memoryCommitPins) []string {
	type dated struct {
		key      string
		revision uint64
	}
	byDialog := map[string][]dated{}
	for key, request := range state.Requests {
		dialog, _, _ := strings.Cut(key, "\n")
		byDialog[dialog] = append(byDialog[dialog], dated{key, request.DialogRevision})
	}
	newest := make(map[string]bool, len(byDialog)*memoryReceiptsPerDialog)
	for _, receipts := range byDialog {
		sort.Slice(receipts, func(i, j int) bool {
			if receipts[i].revision != receipts[j].revision {
				return receipts[i].revision > receipts[j].revision
			}
			return receipts[i].key > receipts[j].key
		})
		for index := 0; index < len(receipts) && index < memoryReceiptsPerDialog; index++ {
			newest[receipts[index].key] = true
		}
	}
	var evicted []string
	for key, request := range state.Requests {
		if newest[key] || len(request.Notes) > 0 || request.Generation == state.Generation ||
			state.NotesGeneration != "" && request.Generation == state.NotesGeneration || pins.keys[key] || pins.generations[request.Generation] {
			continue
		}
		delete(state.Requests, key)
		evicted = append(evicted, request.Generation)
	}
	sort.Strings(evicted)
	return evicted
}

// memoryKeptDirectories names the generations whose directories a published
// state keeps: the active one, its note snapshot (a schema/1 one included),
// every generation whose commit changed notes, since it holds those note
// revisions, and pinned ones. A superseded generation that changed no notes
// needs none: replays are answered from its receipt, and its notes are those
// of its global revision (publishedGeneration). Every other directory is
// removed, so the store grows with dialogs and receipts only through the
// published state.json, not through a copy of it per kept receipt.
func memoryKeptDirectories(state memoryState, pins memoryCommitPins) map[string]bool {
	keep := map[string]bool{state.Generation: true}
	if state.NotesGeneration != "" {
		keep[state.NotesGeneration] = true
	}
	for _, request := range state.Requests {
		if len(request.Notes) > 0 {
			keep[request.Generation] = true
		}
	}
	for generation := range pins.generations {
		keep[generation] = true
	}
	return keep
}

// memoryStoreJanitor removes the generation directories of one store root in
// the background, outside the store locks. Nothing reads a directory once
// memoryKeptDirectories leaves it out, so no reader loses one it still needs.
type memoryStoreJanitor struct {
	mu         sync.Mutex
	work       sync.Mutex // serializes removals and sweeps of the root
	pending    map[string]bool
	sweep      bool
	sweepArmed bool
	lastSweep  time.Time
	running    bool
	idle       chan struct{}
	// The pins of the latest commit. Every operation pins the generation
	// that was active when it was admitted, so these pins and the active
	// generation cover every pin a sweep must respect.
	lastPins memoryCommitPins
	remove   func(string) error // test hook; nil removes the directory tree
}

// Keyed like memoryStoreLocks: every MemoryStore value of a root shares one.
var memoryStoreJanitors sync.Map

func (s *MemoryStore) janitor() *memoryStoreJanitor {
	value, _ := memoryStoreJanitors.LoadOrStore(strings.ToLower(s.root), &memoryStoreJanitor{pending: map[string]bool{}})
	return value.(*memoryStoreJanitor)
}

// Call under j.mu.
func (j *memoryStoreJanitor) startLocked(store *MemoryStore) {
	if j.running {
		return
	}
	j.running, j.idle = true, make(chan struct{})
	go store.runJanitor(j)
}

// Call under j.mu.
func (j *memoryStoreJanitor) removerLocked() func(string) error {
	if j.remove != nil {
		return j.remove
	}
	return os.RemoveAll
}

// scheduleGenerationRemoval queues directories a published commit no longer needs.
func (s *MemoryStore) scheduleGenerationRemoval(ids []string) {
	if len(ids) == 0 {
		return
	}
	j := s.janitor()
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, id := range ids {
		j.pending[id] = true
	}
	j.startLocked(s)
}

// scheduleSweep arms the periodic sweep: the first one shortly after the store
// is first used in this process, later ones at most once per sweep interval.
func (s *MemoryStore) scheduleSweep(now time.Time) {
	j := s.janitor()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.sweepArmed || !j.lastSweep.IsZero() && now.Sub(j.lastSweep) < memoryGenerationSweepAge {
		return
	}
	j.sweepArmed = true
	delay := time.Duration(0)
	if j.lastSweep.IsZero() {
		delay = memoryGenerationSweepDelay
	}
	time.AfterFunc(delay, func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.sweep = true
		j.startLocked(s)
	})
}

func (s *MemoryStore) runJanitor(j *memoryStoreJanitor) {
	for {
		j.mu.Lock()
		if len(j.pending) == 0 && !j.sweep {
			j.running = false
			close(j.idle)
			j.mu.Unlock()
			return
		}
		ids := make([]string, 0, len(j.pending))
		for id := range j.pending {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		sweep, remove := j.sweep, j.removerLocked()
		j.pending, j.sweep = map[string]bool{}, false
		j.mu.Unlock()

		j.work.Lock()
		for _, id := range ids {
			if directory, ok := s.ownedGenerationDirectory(id); ok {
				_ = remove(directory)
			}
		}
		if sweep {
			_, _ = s.sweepGenerations(memoryGenerationSweepAge, remove)
		}
		j.work.Unlock()
		if sweep {
			j.mu.Lock()
			j.lastSweep, j.sweepArmed = time.Now(), false
			j.mu.Unlock()
		}
	}
}

// waitJanitor waits until the root has no queued or running removal, at most
// for timeout. It reports whether the janitor became idle.
func (s *MemoryStore) waitJanitor(timeout time.Duration) bool {
	j := s.janitor()
	deadline := time.Now().Add(timeout)
	for {
		j.mu.Lock()
		idle, running := j.idle, j.running
		j.mu.Unlock()
		remaining := time.Until(deadline)
		if !running || remaining <= 0 {
			return !running
		}
		timer := time.NewTimer(remaining)
		select {
		case <-idle:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// ownedGenerationDirectory returns the directory of a generation only when
// every directory from the store's parent down to it is a plain directory, so
// removal can never follow a link out of the store.
func (s *MemoryStore) ownedGenerationDirectory(id string) (string, bool) {
	if !memoryGenerationName.MatchString(id) {
		return "", false
	}
	directory := s.generationPath(id)
	for _, current := range []string{filepath.Dir(s.root), s.root, filepath.Dir(directory), directory} {
		if ensureMemoryDirectory(current, false) != nil {
			return "", false
		}
	}
	return directory, true
}

// Sweep removes the generation directories the published state does not keep
// (memoryKeptDirectories). A directory of a published receipt goes at once:
// nothing reads it, and a stopped removal or an older layout leaves such
// directories behind. An unreferenced directory goes once it is minAge old: it
// may belong to a commit still in flight, or be left by a crash before
// publication or by a forgotten receipt. A store with no published state is
// left untouched, and nothing but generation directories is ever removed.
func (s *MemoryStore) Sweep(minAge time.Duration) (int, error) {
	j := s.janitor()
	j.mu.Lock()
	remove := j.removerLocked()
	j.mu.Unlock()
	j.work.Lock()
	defer j.work.Unlock()
	return s.sweepGenerations(minAge, remove)
}

// Call with j.work held.
func (s *MemoryStore) sweepGenerations(minAge time.Duration, remove func(string) error) (int, error) {
	generations := filepath.Join(s.root, "generations")
	for _, directory := range []string{filepath.Dir(s.root), s.root, generations} {
		if err := ensureMemoryDirectory(directory, false); err != nil {
			if os.IsNotExist(err) {
				return 0, nil
			}
			return 0, memoryError("storage", err.Error())
		}
	}
	j := s.janitor()
	s.mu.RLock()
	_, err := os.Lstat(s.activePath())
	if os.IsNotExist(err) {
		s.mu.RUnlock()
		return 0, nil
	}
	var active *memoryGeneration
	var entries []os.DirEntry
	if err == nil {
		active, err = s.loadActive()
	}
	if err == nil {
		entries, err = os.ReadDir(generations)
	}
	var keep map[string]bool
	if err == nil {
		// Read under the store lock: the next commit replaces lastPins.
		j.mu.Lock()
		keep = memoryKeptDirectories(active.state, j.lastPins)
		j.mu.Unlock()
	}
	s.mu.RUnlock()
	if err != nil {
		return 0, memoryError("storage", err.Error())
	}
	published := map[string]bool{}
	for _, request := range active.state.Requests {
		published[request.Generation] = true
	}
	now := time.Now()
	removed := 0
	var failure error
	for _, entry := range entries {
		id := entry.Name()
		if !memoryGenerationName.MatchString(id) || keep[id] {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isMemoryReparsePoint(info) ||
			!published[id] && minAge > 0 && now.Sub(info.ModTime()) < minAge {
			continue
		}
		directory, ok := s.ownedGenerationDirectory(id)
		if !ok {
			continue
		}
		if removeErr := remove(directory); removeErr != nil {
			if failure == nil {
				failure = memoryError("storage", removeErr.Error())
			}
			continue
		}
		removed++
	}
	return removed, failure
}
