// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"sync"
)

// hostedGenerationGate is Multidex's admission line for the built-in engine's
// single native generation slot. The worker refuses a second generate with
// ENGINE_BUSY while one is active; bouncing that error with a wall-clock
// patience failed every conversation that arrived during a long reply. The
// gate instead lets one caller own the slot and queues the others in arrival
// order. A waiter leaves the line only when it is granted the slot or when
// its own context is cancelled (Stop); there is no wall-clock bound.
//
// The gate is per engine host, not per epoch: a holder always finishes (or
// fails) its call before it hands over, and every grantee re-qualifies the
// resident model and the CURRENT epoch before dispatching, so a waiter never
// sends into the epoch it queued under once that epoch has been replaced.
// Model loads, unloads and engine restarts never enter this line.
type hostedGenerationGate struct {
	mu      sync.Mutex
	held    bool
	waiters []chan struct{}
}

// acquire blocks until the caller owns the slot or ctx is cancelled. onQueued
// runs once, on the caller's goroutine, before blocking, with the caller's
// 1-based position behind the current holder; it is not called when the slot
// was free. The returned release is idempotent and must run exactly when the
// caller's use of the native slot is over (normally deferred).
func (g *hostedGenerationGate) acquire(ctx context.Context, onQueued func(position int)) (release func(), queued bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	g.mu.Lock()
	if !g.held {
		g.held = true
		g.mu.Unlock()
		return g.releaser(), false, nil
	}
	turn := make(chan struct{})
	g.waiters = append(g.waiters, turn)
	position := len(g.waiters)
	g.mu.Unlock()
	if onQueued != nil {
		// A panicking callback must not leave a dead waiter in the line: the
		// next handOff would grant it the slot and nobody would ever release
		// it, wedging every later generation.
		func() {
			defer func() {
				if r := recover(); r != nil {
					g.leave(turn)
					panic(r)
				}
			}()
			onQueued(position)
		}()
	}
	select {
	case <-turn:
		if err := ctx.Err(); err != nil {
			// Granted and stopped at the same moment: the caller has left, so it
			// must not dispatch; hand the slot straight on.
			g.handOff()
			return nil, true, err
		}
		return g.releaser(), true, nil
	case <-ctx.Done():
	}
	g.leave(turn)
	return nil, true, ctx.Err()
}

// tryAcquire takes the slot only when nobody owns or awaits it.
func (g *hostedGenerationGate) tryAcquire() (release func(), free bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		return nil, false
	}
	g.held = true
	return g.releaser(), true
}

// leave removes a waiter that will not use the slot. If the slot was already
// handed to it, it is passed straight on so the line never stalls behind a
// caller that has left.
func (g *hostedGenerationGate) leave(turn chan struct{}) {
	g.mu.Lock()
	for i, waiter := range g.waiters {
		if waiter == turn {
			g.waiters = append(g.waiters[:i:i], g.waiters[i+1:]...)
			g.mu.Unlock()
			return
		}
	}
	g.mu.Unlock()
	g.handOff()
}

func (g *hostedGenerationGate) releaser() func() {
	var once sync.Once
	return func() { once.Do(g.handOff) }
}

// handOff gives the slot to the oldest waiter, or frees it.
func (g *hostedGenerationGate) handOff() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.waiters) == 0 {
		g.held = false
		return
	}
	next := g.waiters[0]
	g.waiters[0] = nil
	g.waiters = g.waiters[1:]
	close(next)
}

// queued reports how many callers wait behind the current holder.
func (g *hostedGenerationGate) queued() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.waiters)
}
