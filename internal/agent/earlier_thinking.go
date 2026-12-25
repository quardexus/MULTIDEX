// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"os"
	"sync"
)

// earlierThinking is the work behind LearnThinking.
type earlierThinking struct {
	mu      sync.Mutex
	taken   map[string]bool // every conversation once
	waiting []string
	running bool
	closed  bool
	worker  sync.WaitGroup
}

// LearnThinking reads behind the caller, one conversation after another, what
// the headings of earlier versions need: they had nothing beside the
// conversation. Once it is there, the conversation costs nothing here.
func (s *Service) LearnThinking(ids []string) {
	w := &s.earlier
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.taken == nil {
		w.taken = map[string]bool{}
	}
	var fresh []string
	for _, id := range ids {
		if !w.taken[id] {
			w.taken[id] = true
			fresh = append(fresh, id)
		}
	}
	w.waiting = append(fresh, w.waiting...) // shown last, wanted first
	if len(w.waiting) > 0 && !w.running {
		w.running = true
		w.worker.Go(func() {
			for id, ok := w.next(); ok; id, ok = w.next() {
				s.learnEarlierThinking(id)
			}
		})
	}
}

func (s *Service) learnEarlierThinking(id string) {
	if _, err := os.Lstat(s.archive.thinkingFile(id)); err == nil {
		return
	}
	for before, more := uint64(0), true; more; {
		snapshot, err := s.Get(id, before, 50)
		if err != nil || snapshot.StorageError != "" {
			return
		}
		<-s.learnThinking(id, finishedCalls(snapshot))
		if s.earlier.stopping() {
			return
		}
		before, more = snapshot.NextBefore, snapshot.NextBefore != 0
	}
	s.archive.keepThinking(id, true)
}

func (w *earlierThinking) next() (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || len(w.waiting) == 0 {
		w.running = false
		return "", false
	}
	id := w.waiting[0]
	w.waiting = w.waiting[1:]
	return id, true
}

func (w *earlierThinking) stopping() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}

func (w *earlierThinking) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.worker.Wait()
}
