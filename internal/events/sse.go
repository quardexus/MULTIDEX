// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package events provides a simple fan-out event bus for Server-Sent Events.
package events

import "sync"

// Event is a named payload broadcast to all SSE subscribers.
type Event struct {
	Name    string      `json:"name"`
	Payload interface{} `json:"payload"`
}

// Bus multiplexes events to all connected SSE clients.
type Bus struct {
	mu   sync.RWMutex
	subs map[chan Event]struct{}
}

// New creates a ready-to-use Bus.
func New() *Bus {
	return &Bus{subs: make(map[chan Event]struct{})}
}

// Subscribe returns a buffered channel that will receive published events.
func (b *Bus) Subscribe() chan Event {
	ch := make(chan Event, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

// Unsubscribe removes the channel and closes it.
func (b *Bus) Unsubscribe(ch chan Event) {
	b.mu.Lock()
	delete(b.subs, ch)
	b.mu.Unlock()
	close(ch)
}

// Publish broadcasts an event to all subscribers without blocking producers.
// When a subscriber falls behind, discard its oldest queued event and retain
// the newest state. Terminal snapshots (the final message/progress state) must
// be able to heal a dropped streaming delta instead of being dropped itself.
func (b *Bus) Publish(name string, payload interface{}) {
	ev := Event{Name: name, Payload: payload}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}
