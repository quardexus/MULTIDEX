// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"context"
	"sync"
)

type InboxItem struct {
	Seq       uint64   `json:"seq"`
	RequestID string   `json:"request_id"`
	Envelope  Envelope `json:"envelope"`
	// holder is the exact frame document that received the item; every other
	// frame skips it, including after the window policy changes.
	holder string
}

type pendingResult struct {
	app       string
	principal string
	holder    string
	ch        chan CallResponse
}

type Inbox struct {
	mu      sync.Mutex
	seq     map[string]uint64
	items   map[string][]InboxItem
	pending map[string]pendingResult
	changed map[string]chan struct{}
}

func NewInbox() *Inbox {
	return &Inbox{
		seq: make(map[string]uint64), items: make(map[string][]InboxItem),
		pending: make(map[string]pendingResult), changed: make(map[string]chan struct{}),
	}
}

func (i *Inbox) Enqueue(app string, envelope Envelope) <-chan CallResponse {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.seq[app]++
	item := InboxItem{Seq: i.seq[app], RequestID: envelope.ID, Envelope: envelope}
	i.items[app] = append(i.items[app], item)
	if len(i.items[app]) > 256 {
		i.items[app] = i.items[app][len(i.items[app])-256:]
	}
	ch := make(chan CallResponse, 1)
	i.pending[envelope.ID] = pendingResult{app: app, principal: envelope.From, ch: ch}
	i.signalLocked(app)
	return ch
}

func (i *Inbox) Poll(ctx context.Context, app string, since uint64) ([]InboxItem, uint64) {
	for {
		i.mu.Lock()
		items := after(i.items[app], since)
		cursor := i.seq[app]
		if len(items) > 0 {
			i.mu.Unlock()
			return items, cursor
		}
		changed := i.changed[app]
		if changed == nil {
			changed = make(chan struct{})
			i.changed[app] = changed
		}
		i.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, cursor
		case <-changed:
		}
	}
}

// PollSession binds delivery to the exact frame document, including in
// single-window mode. A lost document may already have executed its handler:
// release settles an unknown outcome, never dispatches it to another frame.
// ready reads only that session's current registered handlers, not the union
// used by discovery. commitCurrent must synchronously run its callback only while
// the caller's exact credential remains current. It runs outside the inbox lock
// and must serialize the short claim with credential revocation, not the wait.
func (i *Inbox) PollSession(ctx context.Context, app, session string, since uint64, live func(string) bool, ready func() map[string]bool, commitCurrent func(func()) bool) ([]InboxItem, uint64) {
	for {
		i.mu.Lock()
		changed := i.changed[app]
		if changed == nil {
			changed = make(chan struct{})
			i.changed[app] = changed
		}
		holders := make(map[string]bool)
		for _, pending := range i.pending {
			if pending.app == app && pending.holder != "" {
				holders[pending.holder] = true
			}
		}
		i.mu.Unlock()
		gone := make(map[string]bool)
		for holder := range holders {
			if live == nil || !live(holder) {
				gone[holder] = true
			}
		}
		i.mu.Lock()
		if len(gone) > 0 {
			i.releaseLocked(app, func(holder string) bool { return gone[holder] })
		}
		cursor := i.seq[app]
		i.mu.Unlock()
		items := make([]InboxItem, 0)
		if commitCurrent == nil || !commitCurrent(func() {
			tools := ready()
			i.mu.Lock()
			defer i.mu.Unlock()
			for index := range i.items[app] {
				item := &i.items[app][index]
				// A free item skipped by an ineligible frame stays deliverable even
				// after its cursor advances. The holder may retry the same delivery
				// to post a saved result even after its handler was unregistered.
				if (item.holder == "" && tools[item.Envelope.Payload.Tool]) || (item.holder == session && item.Seq > since) {
					item.holder = session
					pending := i.pending[item.RequestID]
					pending.holder = session
					i.pending[item.RequestID] = pending
					items = append(items, *item)
				}
			}
			cursor = i.seq[app]
		}) {
			return nil, cursor
		}
		if len(items) > 0 {
			return items, cursor
		}
		select {
		case <-ctx.Done():
			return nil, cursor
		case <-changed:
		}
	}
}

// Release settles deliveries whose executing document was lost. A claim is
// not proof that execution did or did not happen; even a read is not replayed.
func (i *Inbox) Release(app, session string) {
	if session == "" {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.releaseLocked(app, func(holder string) bool { return holder == session })
}

func (i *Inbox) releaseLocked(app string, released func(string) bool) {
	for requestID, pending := range i.pending {
		if pending.app != app || pending.holder == "" || !released(pending.holder) {
			continue
		}
		delete(i.pending, requestID)
		i.removeLocked(app, requestID)
		response := failure("transport_error", "frame closed before its result was confirmed; execution outcome is unknown", "", "reconcile the original request before considering a new call; do not retry blindly")
		response.Error.Retryable = false
		response.CallID = requestID
		response.MayHaveExecuted = true
		pending.ch <- response // Enqueue creates a single-result buffered channel.
		close(pending.ch)
	}
	i.signalLocked(app)
}

func (i *Inbox) Complete(app, requestID string, response CallResponse) bool {
	return i.CompleteSession(app, "", requestID, response)
}

func (i *Inbox) CompleteSession(app, session, requestID string, response CallResponse) bool {
	i.mu.Lock()
	pending, ok := i.pending[requestID]
	if !ok || pending.app != app || pending.holder != session {
		i.mu.Unlock()
		return false
	}
	delete(i.pending, requestID)
	i.removeLocked(app, requestID)
	i.mu.Unlock()
	pending.ch <- response
	close(pending.ch)
	return true
}

func (i *Inbox) Ack(app, requestID string) bool {
	return i.AckSession(app, "", requestID)
}

func (i *Inbox) AckSession(app, session, requestID string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	pending, ok := i.pending[requestID]
	if !ok || pending.app != app || pending.holder != session {
		return false
	}
	return i.removeLocked(app, requestID)
}

// Wake rechecks handler readiness of pending long polls. Capture changed
// before reading readiness so a concurrent handshake cannot lose the wake.
func (i *Inbox) Wake(app string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.signalLocked(app)
}

func (i *Inbox) Cancel(requestID string) {
	i.mu.Lock()
	pending, ok := i.pending[requestID]
	if ok {
		delete(i.pending, requestID)
		i.removeLocked(pending.app, requestID)
	}
	i.mu.Unlock()
}

func (i *Inbox) signalLocked(app string) {
	if changed := i.changed[app]; changed != nil {
		close(changed)
		delete(i.changed, app)
	}
}

func (i *Inbox) removeLocked(app, requestID string) bool {
	items := i.items[app]
	for index, item := range items {
		if item.RequestID == requestID {
			i.items[app] = append(items[:index], items[index+1:]...)
			return true
		}
	}
	return false
}

func after(items []InboxItem, since uint64) []InboxItem {
	out := make([]InboxItem, 0)
	for _, item := range items {
		if item.Seq > since && item.holder == "" {
			out = append(out, item)
		}
	}
	return out
}
