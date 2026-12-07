// SPDX-License-Identifier: BSD-3-Clause
// Package nativedrag owns one user-directed transfer across trusted host windows.
// Window identity and pointer samples come from the native adapter, never JSON.
package nativedrag

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"sync"
	"time"
)

const Limit = 65536
const Lifetime = time.Minute

var idPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
var typePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]{0,63}/[a-z0-9][a-z0-9!#$&^_.+-]{0,95}$`)
var ErrInvalid = errors.New("invalid or retired native transfer")

type Window uint64
type Rect struct{ X, Y, Width, Height float64 }
type Source struct {
	Rect
	ID   string `json:"id"`
	Type string `json:"type"`
}
type Target struct {
	Rect
	ID    string   `json:"id"`
	Types []string `json:"types"`
}
type Frame struct {
	Name       string   `json:"name"`
	Session    string   `json:"session"`
	Generation string   `json:"generation"`
	Sources    []Source `json:"sources"`
	Targets    []Target `json:"targets"`
}
type Registration struct {
	Width, Height float64
	Frames        []Frame `json:"frames"`
}
type Begin struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Session    string `json:"session"`
	Generation string `json:"generation"`
	Source     string `json:"source"`
}
type Prepared struct {
	ID   string          `json:"id"`
	Data json.RawMessage `json:"data"`
}

// Sample is an OS observation. X/Y are host CSS coordinates; screen coordinates
// measure the physical gesture independently of which window is under it.
type Sample struct {
	Window                 Window
	X, Y, ScreenX, ScreenY float64
	Down, Escape           bool
}
type Event struct {
	Window     Window          `json:"-"`
	Action     string          `json:"action"`
	ID         string          `json:"id"`
	Format     string          `json:"format,omitempty"`
	From       string          `json:"from,omitempty"`
	Name       string          `json:"name,omitempty"`
	Session    string          `json:"session,omitempty"`
	Generation string          `json:"generation,omitempty"`
	Target     string          `json:"target,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
}
type offer struct {
	Begin
	Owner     Window
	Type      string
	At        time.Time
	X, Y      float64
	Armed     bool
	Data      json.RawMessage
	Hover     Window
	Target    string
	Recipient Frame
}
type Engine struct {
	mu      sync.Mutex
	windows map[Window]Registration
	active  *offer
	now     func() time.Time
	retired map[string]time.Time
}

func New(now func() time.Time) *Engine {
	if now == nil {
		now = time.Now
	}
	return &Engine{windows: map[Window]Registration{}, now: now, retired: map[string]time.Time{}}
}
func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }
func (r Rect) valid(w, h float64) bool {
	return finite(r.X) && finite(r.Y) && finite(r.Width) && finite(r.Height) && r.X >= 0 && r.Y >= 0 && r.Width > 0 && r.Height > 0 && r.X+r.Width <= w+.5 && r.Y+r.Height <= h+.5
}
func (r Rect) contains(x, y float64) bool {
	return x >= r.X && y >= r.Y && x < r.X+r.Width && y < r.Y+r.Height
}
func validRegistration(r Registration) bool {
	if !finite(r.Width) || !finite(r.Height) || r.Width <= 0 || r.Height <= 0 || r.Width > 32768 || r.Height > 32768 || len(r.Frames) > 128 {
		return false
	}
	names := map[string]bool{}
	for _, f := range r.Frames {
		if f.Name == "" || len(f.Name) > 128 || names[f.Name] || f.Session == "" || len(f.Session) > 512 || !idPattern.MatchString(f.Generation) || len(f.Sources) > 64 || len(f.Targets) > 64 {
			return false
		}
		names[f.Name] = true
		ids := map[string]bool{}
		for _, s := range f.Sources {
			if !idPattern.MatchString(s.ID) || ids[s.ID] || !typePattern.MatchString(s.Type) || !s.Rect.valid(r.Width, r.Height) {
				return false
			}
			ids[s.ID] = true
		}
		ids = map[string]bool{}
		for _, t := range f.Targets {
			if !idPattern.MatchString(t.ID) || ids[t.ID] || !t.Rect.valid(r.Width, r.Height) || len(t.Types) == 0 || len(t.Types) > 16 {
				return false
			}
			ids[t.ID] = true
			for _, kind := range t.Types {
				if !typePattern.MatchString(kind) {
					return false
				}
			}
		}
	}
	return true
}
func (e *Engine) Register(w Window, r Registration) ([]Event, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if w == 0 || !validRegistration(r) {
		delete(e.windows, w)
		return e.invalidate(), ErrInvalid
	}
	// Copy untrusted caller-owned slices before keeping the immutable snapshot.
	raw, _ := json.Marshal(r)
	var copy Registration
	_ = json.Unmarshal(raw, &copy)
	e.windows[w] = copy
	return e.invalidate(), nil
}
func (e *Engine) Remove(w Window) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.windows, w)
	return e.invalidate()
}
func (e *Engine) Viewport(w Window) (float64, float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.windows[w]
	return r.Width, r.Height
}
func (e *Engine) Active() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.active != nil }
func (e *Engine) source(o *offer) (Source, bool) {
	for _, f := range e.windows[o.Owner].Frames {
		if f.Name == o.Name && f.Session == o.Session && f.Generation == o.Generation {
			for _, s := range f.Sources {
				if s.ID == o.Source && s.Type == o.Type {
					return s, true
				}
			}
		}
	}
	return Source{}, false
}
func (e *Engine) broadcast(action string, o *offer) []Event {
	var result []Event
	for w := range e.windows {
		result = append(result, Event{Window: w, Action: action, ID: o.ID, Format: o.Type, From: o.Name})
	}
	return result
}
func (e *Engine) cancel() []Event {
	if e.active == nil {
		return nil
	}
	o := e.active
	e.active = nil
	e.retired[o.ID] = e.now()
	return e.broadcast("end", o)
}
func (e *Engine) invalidate() []Event {
	if e.active == nil {
		return nil
	}
	if _, ok := e.source(e.active); !ok || e.now().Sub(e.active.At) >= Lifetime {
		return e.cancel()
	}
	return nil
}
func (e *Engine) Start(w Window, b Begin, s Sample) ([]Event, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	events := e.invalidate()
	for id, at := range e.retired {
		if e.now().Sub(at) >= 2*Lifetime {
			delete(e.retired, id)
		}
	}
	_, used := e.retired[b.ID]
	if e.active != nil || used || len(e.retired) >= 4096 || !idPattern.MatchString(b.ID) || s.Window != w || !s.Down || s.Escape || !finite(s.ScreenX) || !finite(s.ScreenY) {
		return events, ErrInvalid
	}
	o := &offer{Begin: b, Owner: w, At: e.now(), X: s.ScreenX, Y: s.ScreenY}
	for _, f := range e.windows[w].Frames {
		if f.Name == b.Name && f.Session == b.Session && f.Generation == b.Generation {
			for _, src := range f.Sources {
				if src.ID == b.Source && src.Rect.contains(s.X, s.Y) {
					o.Type = src.Type
				}
			}
		}
	}
	if o.Type == "" {
		return events, ErrInvalid
	}
	e.active = o
	return append(events, e.broadcast("offer", o)...), nil
}
func (e *Engine) Prepare(w Window, p Prepared) ([]Event, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	events := e.invalidate()
	o := e.active
	if o == nil || o.Owner != w || o.ID != p.ID || o.Data != nil {
		return events, ErrInvalid
	}
	if len(p.Data) > Limit || !json.Valid(p.Data) {
		return append(events, e.cancel()...), ErrInvalid
	}
	o.Data = append(json.RawMessage(nil), p.Data...)
	return events, nil
}
func (e *Engine) Cancel(w Window, id string) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active != nil && e.active.Owner == w && (id == "" || id == e.active.ID) {
		return e.cancel()
	}
	return nil
}
func (e *Engine) target(s Sample) (Frame, Target, bool) {
	o := e.active
	for _, f := range e.windows[s.Window].Frames {
		if s.Window == o.Owner && f.Name == o.Name {
			continue
		}
		for _, t := range f.Targets {
			if t.Rect.contains(s.X, s.Y) {
				for _, kind := range t.Types {
					if kind == o.Type {
						return f, t, true
					}
				}
			}
		}
	}
	return Frame{}, Target{}, false
}
func (e *Engine) Poll(s Sample) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	events := e.invalidate()
	o := e.active
	if o == nil {
		return events
	}
	if s.Escape || !finite(s.ScreenX) || !finite(s.ScreenY) {
		return append(events, e.cancel()...)
	}
	if math.Hypot(s.ScreenX-o.X, s.ScreenY-o.Y) >= 6 {
		o.Armed = true
	}
	f, t, found := e.target(s)
	if s.Down {
		if o.Hover != s.Window || o.Target != t.ID || o.Recipient.Name != f.Name || o.Recipient.Session != f.Session || o.Recipient.Generation != f.Generation {
			o.Hover = s.Window
			o.Target = t.ID
			o.Recipient = Frame{Name: f.Name, Session: f.Session, Generation: f.Generation}
			for w := range e.windows {
				event := Event{Window: w, Action: "hover", ID: o.ID}
				if found && w == s.Window {
					event.Name = f.Name
					event.Session = f.Session
					event.Generation = f.Generation
					event.Target = t.ID
				}
				events = append(events, event)
			}
		}
		return events
	}
	// Consume before dispatch: no second pointer observation or callback can replay.
	e.active = nil
	e.retired[o.ID] = e.now()
	if o.Armed && o.Data != nil && found && o.Hover == s.Window && o.Target == t.ID && o.Recipient.Name == f.Name && o.Recipient.Session == f.Session && o.Recipient.Generation == f.Generation {
		events = append(events, Event{Window: s.Window, Action: "drop", ID: o.ID, Format: o.Type, From: o.Name, Name: f.Name, Session: f.Session, Generation: f.Generation, Target: t.ID, Data: o.Data})
	}
	return append(events, e.broadcast("end", o)...)
}
