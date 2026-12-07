// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"sync"
	"time"
)

const (
	recentThroughputWindow = 5 * time.Second
	recentThroughputTick   = 500 * time.Millisecond
	rateSampleInterval     = 100 * time.Millisecond
	rateMinimumInterval    = 250 * time.Millisecond
)

type rateSample struct {
	at     time.Time
	tokens int
	bucket int64
}

// recentThroughput measures observed counter changes, never transport deltas
// or the provider's cumulative average. The first positive count is a baseline:
// time spent queued, prefilling or waiting for the first batch is not decode.
// Samples within 100ms are coalesced to bound memory even for fast SSE streams.
type recentThroughput struct {
	phase   string
	started time.Time
	samples []rateSample
}

func phaseTokens(progress GenerationProgress) (int, bool) {
	switch progress.Phase {
	case "decode":
		return progress.CompletionTokens, progress.CompletionTokens >= 0
	case "prefill":
		// Only cache from before this call is excluded. Static prefix work
		// done in this call remains evaluated work after native reuse begins.
		if progress.PromptCached < 0 || progress.PromptProcessed < progress.PromptCached {
			return 0, false
		}
		prepared := min(max(0, progress.PromptPrepared), progress.PromptCached)
		return progress.PromptProcessed - progress.PromptCached + prepared, true
	default:
		return 0, false
	}
}

func (r *recentThroughput) observe(now time.Time, progress GenerationProgress) GenerationProgress {
	count, valid := phaseTokens(progress)
	if progress.Final || !valid {
		*r = recentThroughput{}
		if !progress.Final {
			progress.TokensPerSecond = 0
		}
		return progress
	}
	progress.TokensPerSecond = 0
	if r.phase != progress.Phase || len(r.samples) > 0 &&
		(count < r.samples[len(r.samples)-1].tokens || now.Before(r.samples[len(r.samples)-1].at)) {
		*r = recentThroughput{phase: progress.Phase}
	}
	if count <= 0 {
		return progress
	}
	if len(r.samples) == 0 {
		r.started = now
		r.samples = append(r.samples, rateSample{at: now, tokens: count})
		return progress
	}
	last := r.samples[len(r.samples)-1]
	sample := rateSample{at: now, tokens: count, bucket: int64(now.Sub(r.started) / rateSampleInterval)}
	if len(r.samples) > 1 && sample.bucket == last.bucket {
		r.samples[len(r.samples)-1] = sample
	} else {
		r.samples = append(r.samples, sample)
	}
	progress.TokensPerSecond = r.rate(now)
	return progress
}

func (r *recentThroughput) rate(now time.Time) float64 {
	cutoff := now.Add(-recentThroughputWindow)
	// Keep one sample at/before the window boundary for interpolation.
	for len(r.samples) > 1 && !r.samples[1].at.After(cutoff) {
		r.samples = r.samples[1:]
	}
	if len(r.samples) < 2 {
		return 0
	}
	first, last := r.samples[0], r.samples[len(r.samples)-1]
	if now.Before(last.at) {
		return 0
	}
	start, baseline := first.at, float64(first.tokens)
	if start.Before(cutoff) {
		next := r.samples[1]
		span := next.at.Sub(first.at)
		if span <= 0 {
			return 0
		}
		baseline += float64(next.tokens-first.tokens) * float64(cutoff.Sub(first.at)) / float64(span)
		start = cutoff
	}
	elapsed := now.Sub(start)
	if elapsed < rateMinimumInterval {
		return 0
	}
	return (float64(last.tokens) - baseline) / elapsed.Seconds()
}

type progressTickerFactory func() (<-chan time.Time, func())

// recentProgress serializes provider and clock callbacks. Its clock is idle
// outside measured phases; Close waits for an in-flight sink before returning,
// so a finished call cannot repaint a later call with an old idle snapshot.
type recentProgress struct {
	mu      sync.Mutex
	ctx     context.Context
	now     func() time.Time
	sink    func(GenerationProgress)
	rate    recentThroughput
	last    GenerationProgress
	closed  bool
	wake    chan struct{}
	done    chan struct{}
	stopped chan struct{}
}

func newRecentProgress(ctx context.Context, sink func(GenerationProgress)) *recentProgress {
	return newRecentProgressClock(ctx, sink, time.Now, func() (<-chan time.Time, func()) {
		ticker := time.NewTicker(recentThroughputTick)
		return ticker.C, ticker.Stop
	})
}

func newRecentProgressClock(ctx context.Context, sink func(GenerationProgress), now func() time.Time, factory progressTickerFactory) *recentProgress {
	p := &recentProgress{ctx: ctx, now: now, sink: sink, wake: make(chan struct{}, 1),
		done: make(chan struct{}), stopped: make(chan struct{})}
	go p.run(factory)
	return p
}

func (p *recentProgress) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *recentProgress) observe(progress GenerationProgress) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil {
		return
	}
	p.last = p.rate.observe(p.now(), progress)
	p.sink(p.last)
	p.signal()
}

// reset is called at the dispatch boundary, including provider-owned retries.
// It does not erase the initial zero-counter prefill notice before a first call.
func (p *recentProgress) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil {
		return
	}
	if len(p.rate.samples) > 0 {
		p.last = GenerationProgress{}
		p.sink(p.last)
	}
	p.rate = recentThroughput{}
	p.signal()
}

func (p *recentProgress) tick() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil || p.last.Final {
		return
	}
	// An idle clock sample confirms an unchanged counter; it is not a token.
	// Retaining it keeps a later batch from being interpolated across the pause.
	progress := p.rate.observe(p.now(), p.last)
	if progress.TokensPerSecond == p.last.TokensPerSecond {
		return
	}
	p.last = progress
	p.sink(p.last)
}

func (p *recentProgress) run(factory progressTickerFactory) {
	var ticks <-chan time.Time
	var stop func()
	defer func() {
		if stop != nil {
			stop()
		}
		close(p.stopped)
	}()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-p.done:
			return
		case <-p.wake:
			p.mu.Lock()
			active := len(p.rate.samples) > 0 && !p.closed
			p.mu.Unlock()
			if active && ticks == nil {
				ticks, stop = factory()
			} else if !active && ticks != nil {
				stop()
				ticks, stop = nil, nil
			}
		case <-ticks:
			p.tick()
		}
	}
}

func (p *recentProgress) close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.done)
	}
	p.mu.Unlock()
	<-p.stopped
}
