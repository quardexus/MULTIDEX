// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package modulewindow owns same-process module windows. All state methods run
// on the UI thread; only the watchdog posts back through the guarded dispatcher.
package modulewindow

import (
	"log"
	"regexp"
	"sync"
	"time"
)

var moduleName = regexp.MustCompile(`^[a-z0-9-]+$`)
var requestID = regexp.MustCompile(`^[a-f0-9]{32}$`)
var frameSession = regexp.MustCompile(`^[1-9][0-9]*\.[A-Za-z0-9_-]{16,128}$`)

type Event struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}
type Window struct {
	Destroy  func()
	Navigate func()
}
type Hooks struct {
	Dispatch func(func())
	Create   func(name, id string) (*Window, error)
	Allowed  func(name string) bool
	Revoke   func(name, session string)
	Notify   func(Event)
	Timeout  time.Duration
}
type entry struct {
	id, name, session string
	window            *Window
	ready             bool
	timer             *time.Timer
}
type Manager struct {
	hooks     Hooks
	entries   map[string]*entry
	names     map[string]string
	completed map[string]bool
	guard     sync.Mutex
	stopped   bool
}

func New(h Hooks) *Manager {
	if h.Timeout <= 0 {
		h.Timeout = 60 * time.Second
	}
	return &Manager{hooks: h, entries: make(map[string]*entry), names: make(map[string]string), completed: make(map[string]bool)}
}
func (m *Manager) post(f func()) {
	m.guard.Lock()
	defer m.guard.Unlock()
	if !m.stopped {
		m.hooks.Dispatch(func() {
			if !m.closed() {
				f()
			}
		})
	}
}
func (m *Manager) closed() bool { m.guard.Lock(); defer m.guard.Unlock(); return m.stopped }

// Open reserves the module before native construction. A repeated request has
// the same outcome; a second identity for an in-flight module is refused.
func (m *Manager) Open(name, id string) bool {
	if m.closed() || len(name) > 128 || !moduleName.MatchString(name) || !requestID.MatchString(id) {
		return false
	}
	if m.completed[id] {
		return false
	}
	if old := m.entries[id]; old != nil {
		return old.name == name
	}
	if len(m.entries) >= 16 || m.names[name] != "" || !m.hooks.Allowed(name) {
		return false
	}
	e := &entry{name: name, id: id}
	m.entries[id] = e
	m.names[name] = id
	m.post(func() {
		if m.entries[id] != e {
			return
		}
		w, err := m.hooks.Create(name, id)
		if err != nil || w == nil {
			if err != nil {
				log.Printf("modulewindow: failed to open %q: %v", name, err)
			}
			m.close(id, "failed")
			return
		}
		// Native construction can pump messages; cancellation may have won meanwhile.
		if m.entries[id] != e || m.closed() {
			w.Destroy()
			return
		}
		e.window = w
		e.timer = time.AfterFunc(m.hooks.Timeout, func() {
			m.post(func() {
				if !e.ready {
					m.close(id, "failed")
				}
			})
		})
		w.Navigate()
	})
	return true
}
func (m *Manager) Track(id, session string) bool {
	e := m.entries[id]
	if e == nil || e.window == nil || !frameSession.MatchString(session) {
		return false
	}
	if e.session != "" && e.session != session {
		m.hooks.Revoke(e.name, e.session)
	}
	e.session = session
	return true
}
func (m *Manager) Ready(id string) bool {
	e := m.entries[id]
	if e == nil || e.window == nil || e.session == "" {
		return false
	}
	if !e.ready {
		e.ready = true
		e.timer.Stop()
		m.hooks.Notify(Event{id, e.name, "ready"})
	}
	return true
}

// Close is deferred through the main view, so child WM_CLOSE/WebMessage stacks
// have returned before native destruction. It never terminates the message loop.
func (m *Manager) Close(id string) {
	m.post(func() {
		if m.entries[id] == nil {
			m.hooks.Notify(Event{ID: id, State: "failed"})
			return
		}
		m.close(id, "closed")
	})
}
func (m *Manager) Fail(id string) { m.post(func() { m.close(id, "failed") }) }
func (m *Manager) close(id, state string) {
	e := m.entries[id]
	if e == nil {
		return
	}
	delete(m.entries, id)
	delete(m.names, e.name)
	if len(m.completed) >= 256 {
		m.completed = make(map[string]bool)
	}
	m.completed[id] = true
	if e.timer != nil {
		e.timer.Stop()
	}
	if e.session != "" {
		m.hooks.Revoke(e.name, e.session)
	}
	if e.window != nil {
		e.window.Destroy()
	}
	if !e.ready && state == "closed" {
		state = "failed"
	}
	m.hooks.Notify(Event{id, e.name, state})
}
func (m *Manager) CloseAll() {
	m.guard.Lock()
	m.stopped = true
	m.guard.Unlock()
	for id := range m.entries {
		m.close(id, "closed")
	}
}

// List lets a fresh main document recover native ownership after a renderer
// reload. Sessions and credentials never leave this manager through the list.
func (m *Manager) List() []Event {
	result := make([]Event, 0, len(m.entries))
	for _, entry := range m.entries {
		state := "pending"
		if entry.ready {
			state = "ready"
		}
		result = append(result, Event{entry.id, entry.name, state})
	}
	return result
}
