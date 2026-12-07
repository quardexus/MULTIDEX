// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"strings"
	"sync"
	"time"
)

// Application event fan-out (GET /api/v1/bus/stream). Delivery is notification
// grade by contract: the inbox long-poll stays the authoritative channel for
// anything that must arrive, an event only says "look now". Consequences the
// implementation must honor:
//   - Publish NEVER blocks, whatever any subscriber does;
//   - a slow subscriber loses its OLDEST queued events first and is told how
//     many were dropped, so falling behind is visible, not silent;
//   - the buffer is internal mechanics, not a user-facing quota — nothing
//     here rejects, throttles or disconnects anybody.
const subscriberBuffer = 64

type BusEvent struct {
	Seq     uint64      `json:"seq"`
	At      time.Time   `json:"at"`
	From    string      `json:"from"`
	Event   string      `json:"event"`
	Payload interface{} `json:"payload,omitempty"`
}

type EventHub struct {
	mu       sync.Mutex
	registry *Registry
	seq      uint64
	subs     map[*EventSubscription]struct{}
}

type EventSubscription struct {
	hub      *EventHub
	app      string
	patterns []string

	mu      sync.Mutex
	queue   []BusEvent
	dropped uint64
	wake    chan struct{}
	closed  bool
}

func newEventHub(registry *Registry) *EventHub {
	return &EventHub{registry: registry, subs: make(map[*EventSubscription]struct{})}
}

// Subscribe registers app for events matching any of patterns. The caller
// owns the subscription and must Close it when its stream ends.
func (h *EventHub) Subscribe(app string, patterns []string) *EventSubscription {
	if len(patterns) == 0 {
		patterns = []string{"*"}
	}
	subscription := &EventSubscription{
		hub: h, app: app, patterns: append([]string(nil), patterns...),
		wake: make(chan struct{}, 1),
	}
	h.mu.Lock()
	h.subs[subscription] = struct{}{}
	h.mu.Unlock()
	return subscription
}

// Publish fans one already-validated event out to every subscriber that both
// matches a pattern and is allowed to see the emitting app.
func (h *EventHub) Publish(from, event string, payload interface{}) {
	h.mu.Lock()
	h.seq++
	message := BusEvent{Seq: h.seq, At: time.Now().UTC(), From: from, Event: event, Payload: payload}
	targets := make([]*EventSubscription, 0, len(h.subs))
	for subscription := range h.subs {
		targets = append(targets, subscription)
	}
	h.mu.Unlock()
	for _, subscription := range targets {
		if !matchAnyEventPattern(subscription.patterns, from, event) {
			continue
		}
		if subscription.app != from && !eventVisible(h.registry, subscription.app, from) {
			continue
		}
		subscription.push(message)
	}
}

func (s *EventSubscription) push(message BusEvent) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if len(s.queue) >= subscriberBuffer {
		drop := len(s.queue) - subscriberBuffer + 1
		s.queue = append(s.queue[:0], s.queue[drop:]...)
		s.dropped += uint64(drop)
	}
	s.queue = append(s.queue, message)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Drain returns everything queued plus the number of events lost to the
// bounded buffer since the previous drain.
func (s *EventSubscription) Drain() ([]BusEvent, uint64) {
	s.mu.Lock()
	events := s.queue
	dropped := s.dropped
	s.queue = nil
	s.dropped = 0
	s.mu.Unlock()
	return events, dropped
}

// Wake signals between a push and the next Drain; a pending signal is never
// lost because the channel holds one buffered token.
func (s *EventSubscription) Wake() <-chan struct{} { return s.wake }

func (s *EventSubscription) Close() {
	s.mu.Lock()
	s.closed = true
	s.queue = nil
	s.mu.Unlock()
	s.hub.mu.Lock()
	delete(s.hub.subs, s)
	s.hub.mu.Unlock()
}

// ValidEventPattern accepts "*", "<app>.*" and "<app>.<event>", where <app>
// follows the app-name grammar and <event> the tool/event member grammar.
func ValidEventPattern(pattern string) bool {
	if pattern == "*" {
		return true
	}
	dot := strings.LastIndexByte(pattern, '.')
	if dot <= 0 || dot == len(pattern)-1 {
		return false
	}
	app, member := pattern[:dot], pattern[dot+1:]
	if !appNameRE.MatchString(app) {
		return false
	}
	return member == "*" || memberNameOK(member)
}

func memberNameOK(name string) bool {
	if len(name) == 0 || len(name) > 32 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func matchAnyEventPattern(patterns []string, from, event string) bool {
	for _, pattern := range patterns {
		if pattern == "*" {
			return true
		}
		dot := strings.LastIndexByte(pattern, '.')
		if dot < 0 {
			continue
		}
		if pattern[:dot] != from {
			continue
		}
		if member := pattern[dot+1:]; member == "*" || member == event {
			return true
		}
	}
	return false
}

// eventVisible mirrors the /api/v1/bus/registry filter: a subscriber may watch
// an app it could also see there — through a wildcard or per-tool/skill uses
// declaration. Same rule, one consent story.
func eventVisible(registry *Registry, subscriber, emitter string) bool {
	if registry == nil {
		return false
	}
	entry, ok := registry.Describe(emitter)
	if !ok || entry.API == nil {
		return false
	}
	if registry.AllowedByDeclaration(subscriber, emitter, "*") {
		return true
	}
	for _, tool := range entry.API.Tools {
		if registry.AllowedByDeclaration(subscriber, emitter, tool.Name) {
			return true
		}
	}
	for _, skill := range entry.API.Skills {
		if registry.AllowedByDeclaration(subscriber, emitter, skill.Name) {
			return true
		}
	}
	return false
}
