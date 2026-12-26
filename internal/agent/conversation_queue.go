// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"sync"
	"time"
)

// conversationQueue is work behind the callers, one conversation after another.
// What a list showed last is wanted first.
type conversationQueue struct {
	again   time.Duration // zero: every conversation once
	mu      sync.Mutex
	taken   map[string]time.Time
	waiting []string
	running bool
	closed  bool
	worker  sync.WaitGroup
}

func (q *conversationQueue) add(ids []string, work func(id string)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	var wanted []string
	seen := map[string]bool{}
	for _, list := range [][]string{ids, q.waiting} {
		for _, id := range list {
			if !seen[id] && q.dueLocked(id) {
				wanted = append(wanted, id)
			}
			seen[id] = true
		}
	}
	q.waiting = wanted
	if len(wanted) > 0 && !q.running {
		q.running = true
		q.worker.Go(func() {
			for id, ok := q.next(); ok; id, ok = q.next() {
				work(id)
			}
		})
	}
}

func (q *conversationQueue) dueLocked(id string) bool {
	at, known := q.taken[id]
	return !known || q.again > 0 && time.Since(at) >= q.again
}

// take lets a caller do the work itself, unless it was done.
func (q *conversationQueue) take(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.takeLocked(id)
}

func (q *conversationQueue) takeLocked(id string) bool {
	if q.closed || !q.dueLocked(id) {
		return false
	}
	if q.taken == nil {
		q.taken = map[string]time.Time{}
	}
	q.taken[id] = time.Now()
	return true
}

func (q *conversationQueue) next() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for !q.closed && len(q.waiting) > 0 {
		id := q.waiting[0]
		q.waiting = q.waiting[1:]
		if q.takeLocked(id) {
			return id, true
		}
	}
	q.running = false
	return "", false
}

func (q *conversationQueue) stopping() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

func (q *conversationQueue) stop() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
}
