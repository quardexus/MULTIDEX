// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/agentkit/codexapp"
)

const maxCodexObservedThreads = 1024
const codexDescendantQuestionWait = 3 * time.Second

type codexDescendant struct {
	parent, turn                    string
	provenSource, blocked, finished bool
	turnContext                     context.Context
	cancelTurn                      context.CancelFunc
}

type codexThreadMetadata struct {
	ID             string          `json:"id"`
	Source         json.RawMessage `json:"source"`
	ParentThreadID *string         `json:"parentThreadId"`
}

type codexMetadataRead struct {
	done chan struct{}
	err  error
}

// Only app-server thread metadata establishes lineage. A user-input request,
// item, tool result, shared sessionId or an agent nickname cannot grant access.
// The schema is Thread.source.subAgent.thread_spawn.parent_thread_id (CLI .163).
type codexDescendants struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	root    string
	threads map[string]*codexDescendant
	changed chan struct{}
	closed  bool
	lookup  func(context.Context, string) (codexThreadMetadata, error)
	reads   map[string]*codexMetadataRead
}

func newCodexDescendants(ctx context.Context) *codexDescendants {
	ctx, cancel := context.WithCancel(ctx)
	return &codexDescendants{ctx: ctx, cancel: cancel, threads: map[string]*codexDescendant{}, changed: make(chan struct{}), reads: map[string]*codexMetadataRead{}}
}

func (d *codexDescendants) signalLocked() { close(d.changed); d.changed = make(chan struct{}) }
func (d *codexDescendants) bindRoot(id string) {
	d.mu.Lock()
	d.root = id
	d.signalLocked()
	d.mu.Unlock()
}
func (d *codexDescendants) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.closed = true
	d.cancel()
	d.signalLocked()
}

func validCodexScopeID(id string) bool {
	return agentkit.ValidateNativeID(agentkit.KindCodex, id) == nil
}

func codexSpawnParent(source json.RawMessage) (string, bool) {
	var value struct {
		SubAgent struct {
			Spawn *struct {
				Parent string `json:"parent_thread_id"`
				Depth  *int32 `json:"depth"`
			} `json:"thread_spawn"`
		} `json:"subAgent"`
	}
	if json.Unmarshal(source, &value) != nil || value.SubAgent.Spawn == nil {
		return "", false
	}
	spawn := value.SubAgent.Spawn
	return spawn.Parent, spawn.Depth != nil && *spawn.Depth > 0 && validCodexScopeID(spawn.Parent)
}

func (d *codexDescendants) provenLocked(id string) bool {
	seen := map[string]bool{}
	for id != d.root {
		if id == "" || seen[id] {
			return false
		}
		seen[id] = true
		node := d.threads[id]
		if node == nil || node.blocked || !node.provenSource {
			return false
		}
		id = node.parent
	}
	return d.root != ""
}

// codexEventThread names the thread an event belongs to.
func codexEventThread(event codexapp.Notification) (fields map[string]json.RawMessage, thread codexThreadMetadata, ok bool) {
	if json.Unmarshal(event.Params, &fields) != nil {
		return nil, thread, false
	}
	if event.Method == "thread/started" {
		ok = json.Unmarshal(fields["thread"], &thread) == nil
	} else {
		ok = json.Unmarshal(fields["threadId"], &thread.ID) == nil
	}
	return fields, thread, ok
}

// observe returns true only for an explicitly foreign thread. Root events
// continue through the existing exact-identity and method-specific decoder.
// Quarantining unknown foreign events does not authorize their user questions.
func (d *codexDescendants) observe(event codexapp.Notification) bool {
	fields, thread, ok := codexEventThread(event)
	if !ok {
		return false
	}
	id, source, advertisedParent := thread.ID, thread.Source, thread.ParentThreadID
	d.mu.Lock()
	defer d.mu.Unlock()
	if id == "" || id == d.root {
		return false
	}
	if d.closed || !validCodexScopeID(id) {
		return true
	}
	node := d.threads[id]
	if node == nil {
		if len(d.threads) >= maxCodexObservedThreads {
			return true
		}
		node = &codexDescendant{}
		d.threads[id] = node
	}
	switch event.Method {
	case "thread/started":
		previouslyProven := map[string]bool{}
		for threadID, child := range d.threads {
			if child.cancelTurn != nil && d.provenLocked(threadID) {
				previouslyProven[threadID] = true
			}
		}
		parent, valid := codexSpawnParent(source)
		if !valid || parent == id || advertisedParent != nil && *advertisedParent != parent || node.provenSource && node.parent != parent {
			node.blocked = true
		} else {
			node.parent, node.provenSource = parent, true
		}
		// Conflicting metadata invalidates already waiting descendants too.
		for threadID := range previouslyProven {
			if !d.provenLocked(threadID) {
				d.threads[threadID].cancelTurn()
			}
		}
	case "turn/started", "turn/completed":
		var turn struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(fields["turn"], &turn) != nil || strings.TrimSpace(turn.ID) == "" || len(turn.ID) > 256 {
			return true
		}
		if event.Method == "turn/started" {
			if node.turn != turn.ID {
				if node.cancelTurn != nil {
					node.cancelTurn()
				}
				node.turn, node.finished = turn.ID, false
				node.turnContext, node.cancelTurn = context.WithCancel(d.ctx)
			}
		} else if node.turn == "" || node.turn == turn.ID {
			node.turn, node.finished = turn.ID, true
			if node.cancelTurn != nil {
				node.cancelTurn()
			}
		}
	}
	d.signalLocked()
	return true
}

// .163 sends child events without thread/started. Metadata-only thread/read is
// therefore required for question authorization; it never starts a model turn.
// Concurrent child questions share one bounded read of each ancestor.
func (d *codexDescendants) readMetadata(ctx context.Context, id string) error {
	d.mu.Lock()
	if read := d.reads[id]; read != nil {
		d.mu.Unlock()
		select {
		case <-read.done:
			return read.err
		case <-ctx.Done():
			return ctx.Err()
		case <-d.ctx.Done():
			return d.ctx.Err()
		}
	}
	if d.closed || d.lookup == nil || len(d.reads) >= maxCodexObservedThreads {
		d.mu.Unlock()
		return fmt.Errorf("native child parent metadata lookup is unavailable")
	}
	read := &codexMetadataRead{done: make(chan struct{})}
	d.reads[id] = read
	d.mu.Unlock()
	metadata, err := d.lookup(ctx, id)
	if err == nil && metadata.ID != id {
		err = fmt.Errorf("native child metadata response did not match the requested thread")
	}
	if err == nil {
		raw, marshalErr := json.Marshal(struct {
			Thread codexThreadMetadata `json:"thread"`
		}{metadata})
		err = marshalErr
		if err == nil {
			d.observe(codexapp.Notification{Method: "thread/started", Params: raw})
		}
	}
	d.mu.Lock()
	read.err = err
	close(read.done)
	// A canceled question must not poison later questions from the same child.
	// Existing waiters retain this result; a later request can retry transport.
	if err != nil && d.reads[id] == read {
		delete(d.reads, id)
	}
	d.mu.Unlock()
	return err
}

func (d *codexDescendants) resolve(ctx context.Context, id string, seen map[string]bool) error {
	if !validCodexScopeID(id) || seen[id] || len(seen) >= 32 {
		return fmt.Errorf("native child parent metadata contains an invalid or cyclic ancestry")
	}
	d.mu.Lock()
	if id == d.root {
		d.mu.Unlock()
		return nil
	}
	node := d.threads[id]
	needsRead := node == nil || !node.provenSource && !node.blocked
	d.mu.Unlock()
	if needsRead {
		if err := d.readMetadata(ctx, id); err != nil {
			return err
		}
	}
	d.mu.Lock()
	node = d.threads[id]
	if node == nil || node.blocked || !node.provenSource {
		d.mu.Unlock()
		return fmt.Errorf("native child question has no verified parent-thread metadata")
	}
	parent := node.parent
	d.mu.Unlock()
	seen[id] = true
	return d.resolve(ctx, parent, seen)
}

// The RPC reader invokes user input on a separate goroutine. Waiting here lets
// the notification consumer catch up without blocking the reader or guessing
// lineage from the request itself. Missing metadata fails closed after a bound.
func (d *codexDescendants) questionTurn(ctx context.Context, threadID, turnID string) (context.Context, error) {
	if !validCodexScopeID(threadID) || strings.TrimSpace(turnID) == "" || len(turnID) > 256 {
		return nil, fmt.Errorf("native child question has an invalid thread or turn identity")
	}
	waitCtx, cancel := context.WithTimeout(ctx, codexDescendantQuestionWait)
	stop := context.AfterFunc(d.ctx, cancel)
	defer func() { stop(); cancel() }()
	d.mu.Lock()
	lookupNeeded := d.lookup != nil && !d.provenLocked(threadID)
	d.mu.Unlock()
	if lookupNeeded {
		if err := d.resolve(waitCtx, threadID, map[string]bool{}); err != nil {
			return nil, fmt.Errorf("native child question could not verify parent metadata: %w", err)
		}
	}
	for {
		d.mu.Lock()
		node := d.threads[threadID]
		if d.closed || d.ctx.Err() != nil {
			d.mu.Unlock()
			return nil, fmt.Errorf("native child question cancelled because its root turn ended")
		}
		if node != nil && (node.blocked || node.finished && node.turn == turnID) {
			d.mu.Unlock()
			return nil, fmt.Errorf("native child question does not belong to a verified active descendant turn")
		}
		if node != nil && node.turn == turnID && node.turnContext != nil && d.provenLocked(threadID) {
			turnContext := node.turnContext
			d.mu.Unlock()
			return turnContext, nil
		}
		changed := d.changed
		d.mu.Unlock()
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("native child question could not verify parent metadata and active turn before cancellation or timeout: %w", waitCtx.Err())
		case <-d.ctx.Done():
			return nil, fmt.Errorf("native child question cancelled because its root turn ended")
		case <-changed:
		}
	}
}
