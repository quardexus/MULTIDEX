// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "time"

// Measures observed reasoning intervals, excluding prefill, visible output and
// tools. Multiple reasoning segments in one completion accumulate separately.
// All access is serialized by completionJournal.mu; time.Time retains Go's
// monotonic clock even if the wall clock changes during a long generation.
type reasoningClock struct {
	started time.Time
	elapsed time.Duration
	seen    bool
}

func (c *reasoningClock) observe(field, text string, now time.Time) {
	if text == "" {
		return
	}
	if field == "reasoning" {
		c.seen = true
		if c.started.IsZero() {
			c.started = now
		}
	} else if field == "draft" {
		c.stop(now)
	}
}

func (c *reasoningClock) stop(now time.Time) {
	if !c.started.IsZero() {
		c.elapsed += max(time.Duration(0), now.Sub(c.started))
		c.started = time.Time{}
	}
}

func (c *reasoningClock) finish(now time.Time) *int64 {
	c.stop(now)
	if !c.seen {
		return nil
	}
	ms := c.elapsed.Milliseconds()
	return &ms
}
