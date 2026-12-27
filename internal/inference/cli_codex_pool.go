// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"time"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/agentkit/codexapp"
)

const codexAppIdleTimeout = 5 * time.Minute
const codexAppPoolLimit = 8

// A resident process belongs to one exact native thread. In particular, it is
// never borrowed by another conversation just because the model matches.
type codexAppPool struct {
	mu          sync.Mutex
	entries     map[string]*codexAppLease
	closed      bool
	idleTimeout time.Duration
	limit       int
}

type codexAppLease struct {
	pool        *codexAppPool
	key, config string
	busy        bool
	closing     bool
	generation  uint64
	timer       *time.Timer
	runtime     *codexAppRuntime
}

func newCodexAppPool() *codexAppPool {
	return &codexAppPool{entries: map[string]*codexAppLease{}, idleTimeout: codexAppIdleTimeout, limit: codexAppPoolLimit}
}

func (p *cliProvider) codexRuntimeConfig(system string, native NativeSessionRequest, managed bool) string {
	if !managed || native.Imported {
		system = ""
	}
	raw, _ := json.Marshal([]any{p.path, filepath.Clean(native.WorkDir), p.model, p.effort, managed, native.Imported, native.ProfileID, native.ImportID, system, native.OnQuestion != nil})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (pool *codexAppPool) acquire(ctx context.Context, id, config string) (*codexAppLease, error) {
	pool.mu.Lock()
	if pool.closed {
		pool.mu.Unlock()
		return nil, fmt.Errorf("Codex runtime pool is closed")
	}
	if err := ctx.Err(); err != nil {
		pool.mu.Unlock()
		return nil, err
	}
	if entry := pool.entries[id]; id != "" && entry != nil {
		if entry.busy {
			pool.mu.Unlock()
			return nil, agentkit.ErrNativeSessionBusy
		}
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
		entry.busy = true
		entry.generation++
		if entry.config == config && entry.runtime != nil && entry.runtime.alive() {
			pool.mu.Unlock()
			return entry, nil
		}
		old := entry.runtime
		entry.runtime, entry.config = nil, config
		pool.mu.Unlock()
		if old != nil {
			// The new process resumes the thread and reports a real problem itself.
			if err := old.close(true); err != nil {
				log.Printf("Codex runtime cleanup: %v", err)
			}
		}
		return entry, nil
	}
	// Capacity is bounded. Keep the retiring ID reserved until its process has
	// exited: a concurrent exact resume must never race its native-store flush.
	if len(pool.entries) >= pool.limit {
		var retired *codexAppLease
		for _, entry := range pool.entries {
			if !entry.busy && (entry.runtime == nil || !entry.runtime.hasActiveChildren()) {
				entry.busy, entry.closing = true, true
				if entry.timer != nil {
					entry.timer.Stop()
				}
				retired = entry
				break
			}
		}
		if retired == nil {
			pool.mu.Unlock()
			return nil, fmt.Errorf("Codex resident runtime capacity is busy")
		}
		pool.mu.Unlock()
		if err := pool.retire(retired, true); err != nil {
			log.Printf("Codex runtime cleanup: %v", err)
		}
		return pool.acquire(ctx, id, config)
	}
	key := id
	if key == "" {
		key = "new:" + newUUID()
	}
	entry := &codexAppLease{pool: pool, key: key, config: config, busy: true}
	pool.entries[key] = entry
	pool.mu.Unlock()
	return entry, nil
}

func (pool *codexAppPool) bind(entry *codexAppLease, id string) error {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.closed || entry.closing || pool.entries[entry.key] != entry {
		return fmt.Errorf("Codex runtime pool closed before session binding")
	}
	if existing := pool.entries[id]; existing != nil && existing != entry {
		return agentkit.ErrNativeSessionBusy
	}
	delete(pool.entries, entry.key)
	entry.key = id
	pool.entries[id] = entry
	return nil
}

func (pool *codexAppPool) install(entry *codexAppLease, runtime *codexAppRuntime) error {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.closed || entry.closing || pool.entries[entry.key] != entry {
		return fmt.Errorf("Codex runtime pool closed during launch")
	}
	entry.runtime = runtime
	return nil
}

func (pool *codexAppPool) release(entry *codexAppLease, keep bool) {
	pool.mu.Lock()
	if pool.entries[entry.key] != entry {
		pool.mu.Unlock()
		return
	}
	if keep && !pool.closed && !entry.closing && entry.runtime != nil && entry.runtime.alive() {
		entry.busy = false
		entry.generation++
		generation := entry.generation
		entry.timer = time.AfterFunc(pool.idleTimeout, func() { pool.expire(entry, generation) })
		pool.mu.Unlock()
		return
	}
	entry.busy, entry.closing = true, true
	pool.mu.Unlock()
	if err := pool.retire(entry, false); err != nil {
		log.Printf("Codex runtime cleanup: %v", err)
	}
}

func (pool *codexAppPool) retire(entry *codexAppLease, graceful bool) error {
	var err error
	if entry.runtime != nil {
		err = entry.runtime.close(graceful)
	}
	pool.mu.Lock()
	if pool.entries[entry.key] == entry {
		delete(pool.entries, entry.key)
	}
	pool.mu.Unlock()
	return err
}

func (pool *codexAppPool) expire(entry *codexAppLease, generation uint64) {
	pool.mu.Lock()
	if pool.entries[entry.key] != entry || entry.busy || entry.generation != generation {
		pool.mu.Unlock()
		return
	}
	if entry.runtime != nil && entry.runtime.hasActiveChildren() {
		entry.generation++
		next := entry.generation
		entry.timer = time.AfterFunc(pool.idleTimeout, func() { pool.expire(entry, next) })
		pool.mu.Unlock()
		return
	}
	entry.busy, entry.closing = true, true
	pool.mu.Unlock()
	if err := pool.retire(entry, true); err != nil {
		log.Printf("Codex idle runtime cleanup: %v", err)
	}
}

func (pool *codexAppPool) stop(id string) error {
	pool.mu.Lock()
	entry := pool.entries[id]
	if entry != nil {
		entry.busy, entry.closing = true, true
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	pool.mu.Unlock()
	if entry != nil && entry.runtime != nil {
		return pool.retire(entry, false)
	}
	return nil
}

// Final host output is persisted only after this native-store flush. A live
// terminal supports another call on the resident process, not crash recovery.
func (pool *codexAppPool) finish(ctx context.Context, id string) error {
	pool.mu.Lock()
	entry := pool.entries[id]
	if entry == nil || entry.runtime == nil {
		pool.mu.Unlock()
		return fmt.Errorf("Codex resident runtime is unavailable for final native-store flush")
	}
	if entry.busy && !entry.closing {
		pool.mu.Unlock()
		return agentkit.ErrNativeSessionBusy
	}
	entry.busy, entry.closing = true, true
	if entry.timer != nil {
		entry.timer.Stop()
	}
	pool.mu.Unlock()
	err := entry.runtime.closeContext(ctx, true)
	pool.mu.Lock()
	if pool.entries[entry.key] == entry {
		delete(pool.entries, entry.key)
	}
	pool.mu.Unlock()
	return errors.Join(err, ctx.Err())
}

func (pool *codexAppPool) Close() error {
	pool.mu.Lock()
	pool.closed = true
	var entries []*codexAppLease
	for key, entry := range pool.entries {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		entries = append(entries, entry)
		delete(pool.entries, key)
	}
	pool.mu.Unlock()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for _, entry := range entries {
		if entry.runtime == nil {
			continue
		}
		wg.Add(1)
		go func(entry *codexAppLease) {
			defer wg.Done()
			if err := entry.runtime.close(!entry.busy); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(entry)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// The sole reader continues draining while the host runs its tools. Native
// children retain their runtime and exact lineage across those boundaries.
type codexAppRuntime struct {
	client      nativeCodexClient
	descendants *codexDescendants
	cleanup     func() error
	mu          sync.Mutex
	call        *codexAppCall
	last        *codexAppCall // the newest call, also after its detach
	ended       bool          // no more events
	changed     chan struct{}
	closed      bool
	lastTurn    string
	closeOnce   sync.Once
	closeErr    error
}

type codexAppCall struct {
	*nativeCodexForwarder
	runtime   *codexAppRuntime
	events    chan codexapp.Notification
	stop      chan struct{}
	questions *codexQuestionBridge
	provider  *cliProvider
	stopOnce  sync.Once
}

// Embedding delegates RPC/lifecycle methods while exposing only this call's
// notifications. No two host calls consume the same process concurrently.
type nativeCodexForwarder struct{ nativeCodexClient }

func newCodexAppRuntime() *codexAppRuntime {
	return &codexAppRuntime{descendants: newCodexDescendants(context.Background()), changed: make(chan struct{})}
}

func (runtime *codexAppRuntime) alive() bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.closed || runtime.client == nil {
		return false
	}
	select {
	case <-runtime.client.Done():
		return false
	default:
		return true
	}
}

func (runtime *codexAppRuntime) hasActiveChildren() bool {
	runtime.descendants.mu.Lock()
	defer runtime.descendants.mu.Unlock()
	for _, child := range runtime.descendants.threads {
		// Lineage verification gates question permissions separately. Even an
		// as-yet unclassified native turn must not be killed as an idle runtime.
		if !child.blocked && !child.finished && child.turnContext != nil && child.turnContext.Err() == nil {
			return true
		}
	}
	return false
}

func (runtime *codexAppRuntime) attach(provider *cliProvider, questions *codexQuestionBridge) *codexAppCall {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	call := &codexAppCall{nativeCodexForwarder: &nativeCodexForwarder{runtime.client}, runtime: runtime, events: make(chan codexapp.Notification, 256), stop: make(chan struct{}), questions: questions, provider: provider}
	runtime.call, runtime.last = call, call
	if runtime.ended {
		close(call.events)
	}
	close(runtime.changed)
	runtime.changed = make(chan struct{})
	return call
}

func (runtime *codexAppRuntime) lookup(ctx context.Context, id string) (codexThreadMetadata, error) {
	params := map[string]any{"threadId": id, "includeTurns": false}
	var result struct {
		Thread codexThreadMetadata `json:"thread"`
	}
	runtime.mu.Lock()
	call := runtime.call
	runtime.mu.Unlock()
	if call != nil && call.provider != nil {
		if err := call.provider.recordCodexAppDispatch(ctx, "thread/read", params); err != nil {
			return result.Thread, err
		}
	}
	err := runtime.client.Request(ctx, "thread/read", params, &result)
	return result.Thread, err
}

func (call *codexAppCall) Notifications() <-chan codexapp.Notification { return call.events }

func (call *codexAppCall) detach(turn string) {
	call.stopOnce.Do(func() {
		call.runtime.mu.Lock()
		if call.runtime.call == call {
			call.runtime.call = nil
			if turn != "" {
				call.runtime.lastTurn = turn
			}
			close(call.runtime.changed)
			call.runtime.changed = make(chan struct{})
		}
		close(call.stop)
		call.runtime.mu.Unlock()
		if call.questions != nil {
			call.questions.cancel()
		}
	})
}

func (runtime *codexAppRuntime) pump() {
	defer func() {
		runtime.mu.Lock()
		runtime.ended = true
		// A stop detaches the call, whose turn still waits for the end.
		if runtime.last != nil {
			close(runtime.last.events)
		}
		close(runtime.changed)
		runtime.changed = make(chan struct{})
		runtime.mu.Unlock()
	}()
	for event := range runtime.client.Notifications() {
		runtime.descendants.observe(event)
		runtime.mu.Lock()
		call, lastTurn := runtime.call, runtime.lastTurn
		runtime.mu.Unlock()
		if call == nil {
			continue
		}
		// Late root notifications from the previous terminal are not the next
		// turn's answer or usage. Child notifications still update lineage.
		var scope struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			Turn     struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		_ = json.Unmarshal(event.Params, &scope)
		runtime.descendants.mu.Lock()
		root := runtime.descendants.root
		runtime.descendants.mu.Unlock()
		if lastTurn != "" && scope.ThreadID == root && (scope.TurnID == lastTurn || scope.Turn.ID == lastTurn) {
			continue
		}
		select {
		case call.events <- event:
		case <-call.stop:
		}
	}
}

func (runtime *codexAppRuntime) question(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var scope struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}
	if json.Unmarshal(raw, &scope) != nil {
		return nil, fmt.Errorf("invalid native question scope")
	}
	var childContext context.Context
	for {
		runtime.mu.Lock()
		call, changed, closed, lastTurn := runtime.call, runtime.changed, runtime.closed, runtime.lastTurn
		runtime.mu.Unlock()
		if closed {
			return nil, fmt.Errorf("Codex runtime closed")
		}
		runtime.descendants.mu.Lock()
		root := runtime.descendants.root
		runtime.descendants.mu.Unlock()
		if scope.ThreadID == root && lastTurn != "" && scope.TurnID == lastTurn {
			return nil, fmt.Errorf("native root question belongs to a completed turn")
		}
		if call != nil && call.questions != nil {
			result, err := call.questions.request(ctx, raw)
			if err == nil || call.questions.ctx.Err() == nil {
				return result, err
			}
			// A child question may outlive the root's host-tool boundary. The
			// native RPC has not been answered; wait for the next current host
			// callback rather than retaining a stale call context or failing it.
			if scope.ThreadID == root {
				return nil, err
			}
		}
		if scope.ThreadID != root && childContext == nil {
			var err error
			childContext, err = runtime.descendants.questionTurn(ctx, scope.ThreadID, scope.TurnID)
			if err != nil {
				return nil, err
			}
		}
		var childDone <-chan struct{}
		if childContext != nil {
			childDone = childContext.Done()
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-runtime.client.Done():
			return nil, fmt.Errorf("Codex runtime stopped")
		case <-runtime.descendants.ctx.Done():
			return nil, fmt.Errorf("Codex runtime closed")
		case <-childDone:
			return nil, fmt.Errorf("native child question turn ended while the host was running tools")
		}
	}
}

func (runtime *codexAppRuntime) close(graceful bool) error {
	return runtime.closeContext(context.Background(), graceful)
}

func (runtime *codexAppRuntime) closeContext(ctx context.Context, graceful bool) error {
	// Explicit stop can interrupt a retirement already waiting for a native
	// flush; sync.Once alone would otherwise postpone Stop until that timeout.
	if !graceful && runtime.client != nil {
		_ = runtime.client.Close()
	}
	if graceful && runtime.client != nil {
		stop := context.AfterFunc(ctx, func() { _ = runtime.client.Close() })
		defer stop()
	}
	runtime.closeOnce.Do(func() {
		runtime.mu.Lock()
		runtime.closed = true
		call := runtime.call
		close(runtime.changed)
		runtime.changed = make(chan struct{})
		runtime.mu.Unlock()
		if call != nil {
			call.detach("")
		}
		runtime.descendants.close()
		if runtime.client != nil {
			if graceful {
				closeCtx, cancel := context.WithTimeout(ctx, codexNativeExitGrace)
				runtime.closeErr = runtime.client.CloseGracefully(closeCtx)
				cancel()
			}
			runtime.closeErr = errors.Join(runtime.closeErr, runtime.client.Close())
		}
		if runtime.cleanup != nil {
			runtime.closeErr = errors.Join(runtime.closeErr, runtime.cleanup())
		}
	})
	return runtime.closeErr
}
