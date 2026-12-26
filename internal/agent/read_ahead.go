// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	readAheadAgain   = 5 * time.Minute // the system is trusted to keep what was read
	readAheadFirst   = 12              // conversations of a list that are in sight
	readAheadReaders = 2               // more of them hold up everything else on the disk
)

// Shown prepares behind the caller the conversations of a list: one of them is
// opened next.
func (s *Service) Shown(ids []string) {
	s.ahead.add(ids[:min(len(ids), readAheadFirst)], func(id string) { s.readAhead(id, readAheadReaders) })
	s.earlier.add(ids, s.learnEarlierThinking)
}

// readAhead reads what the first opening of a conversation needs, and forgets
// it. A file that was not read lately takes some twenty milliseconds, and an
// opening asks for ten of them one after another.
func (s *Service) readAhead(id string, readers int) {
	conv := s.peek(id)
	if conv == nil {
		return
	}
	conv.mu.Lock()
	known := conv.loaded || conv.legacy != nil
	conv.mu.Unlock()
	if known {
		return
	}
	lock := s.sessionPurgeLock(id) // a deletion must find no file open
	if !lock.TryLock() {
		return
	}
	defer lock.Unlock()
	if s.sessionDeleted(id) {
		return
	}
	s.workers.mu.Lock()
	jobs := s.workers.unread[id].jobs
	s.workers.mu.Unlock()
	files := append(s.store.recordFiles(id), s.archive.thinkingFile(id))
	helpers := make([][]string, len(jobs))
	wanted := func() bool {
		for readers == readAheadReaders && s.openings.Load() > 0 && s.ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		return s.ctx.Err() == nil
	}
	forEachIndexOf(readers, len(files)+len(jobs), func(index int) {
		if !wanted() {
			return
		}
		if index < len(files) {
			s.store.warm(files[index])
			return
		}
		index -= len(files)
		var job workerRecord
		path := filepath.Join(s.store.workerRoot(), id, jobs[index]+".json")
		if readJSON(s.store.warm(path), &job) == nil && !serviceWorkerRequest(job.Request) && sessionName.MatchString(job.View.Child.SessionID) {
			helpers[index] = s.store.recordFiles(job.View.Child.SessionID)
		}
	})
	files = slices.Concat(helpers...)
	forEachIndexOf(readers, len(files), func(index int) {
		if wanted() {
			s.store.warm(files[index])
		}
	})
}

// recordFiles lists the turns of a conversation and what lies beside them.
func (s *diskStore) recordFiles(id string) (paths []string) {
	entries, _ := os.ReadDir(filepath.Join(s.root, id))
	for _, entry := range entries {
		if entry.Type().IsRegular() && filepath.Ext(entry.Name()) == ".json" {
			paths = append(paths, filepath.Join(s.root, id, entry.Name()))
		}
	}
	return paths
}

func (s *diskStore) warm(path string) string {
	if _, err := readJSONBytes(path); err == nil && s.warmed != nil {
		s.warmed(path)
	}
	return path
}
