// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"fmt"
	"strings"
	"time"
)

// start_at is an absolute first occurrence. The empty schedule makes it a
// one-time task; existing cron/@every tasks may omit start_at entirely.
func agentScheduleStart(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if len(raw) > 64 {
		return time.Time{}, fmt.Errorf("start_at must be an RFC3339 date and time with a timezone")
	}
	start, err := time.Parse(time.RFC3339Nano, raw)
	start = start.UTC()
	if err != nil || start.IsZero() || start.Year() < 1 || start.Year() > 9999 {
		return time.Time{}, fmt.Errorf("start_at must be an RFC3339 date and time with a timezone")
	}
	return start, nil
}

func firstAgentSchedule(spec agentScheduleSpec, now time.Time) (time.Time, error) {
	start, err := agentScheduleStart(spec.StartAt)
	if err != nil {
		return time.Time{}, err
	}
	if !start.IsZero() {
		return start, nil
	}
	if strings.TrimSpace(spec.Schedule) == "" {
		return time.Time{}, fmt.Errorf("a one-time schedule requires start_at")
	}
	return nextSchedule(spec.Schedule, now.UTC())
}

// Anchored intervals stay on their original cadence even after a busy session
// or host downtime. One due occurrence is admitted; missed periods are skipped.
func followingAgentSchedule(spec agentScheduleSpec, after time.Time) (time.Time, error) {
	after = after.UTC()
	start, err := agentScheduleStart(spec.StartAt)
	if err != nil {
		return time.Time{}, err
	}
	if !start.IsZero() && strings.HasPrefix(strings.TrimSpace(spec.Schedule), "@every ") {
		firstNext, err := nextSchedule(spec.Schedule, start)
		if err != nil {
			return time.Time{}, err
		}
		interval := firstNext.Sub(start)
		next := start
		for !next.After(after) {
			// Time.Sub saturates for spans over ~292 years. Advancing in
			// bounded jumps also handles dates outside that range without overflow.
			next = next.Add((after.Sub(next) / interval) * interval).Add(interval)
		}
		return next, nil
	}
	return nextSchedule(spec.Schedule, after)
}
