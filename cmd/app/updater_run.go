// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"context"
	"log"
	"time"
)

// updateRun reports one update attempt: every stage to the interface, and to
// observe, the orchestrator's callback.
type updateRun struct {
	id       uint64
	version  string
	size     int64
	publish  func(string, interface{})
	observe  func(string, string)
	progress downloadProgressThrottle

	outcome, detail string // how the attempt ended, unless it goes on to the restart
}

func (u *updateRun) emit(stage string, extra map[string]interface{}) {
	payload := map[string]interface{}{"stage": stage, "version": u.version}
	for key, value := range extra {
		payload[key] = value
	}
	switch stage {
	case "error":
		u.outcome = "failed"
		u.detail, _ = extra["error"].(string)
	case "cancelled":
		u.outcome = stage
	default:
		if u.observe != nil {
			u.observe(stage, "")
		}
	}
	if u.publish != nil {
		u.publish("self_update", payload)
	}
}

func (u *updateRun) startDownload() {
	u.emit("downloading", map[string]interface{}{"done": int64(0), "total": u.size})
}

func (u *updateRun) downloaded(done, total int64) {
	if u.progress.allow(done, total) {
		u.emit("downloading", map[string]interface{}{"done": done, "total": total})
	}
}

func (u *updateRun) fail(err error) {
	log.Printf("Update to v%s failed: %v", u.version, err)
	u.emit("error", map[string]interface{}{"error": err.Error()})
}

func (u *updateRun) cancelled(when string) {
	log.Printf("Update to v%s cancelled %s", u.version, when)
	u.emit("cancelled", nil)
}

// showRestart gives the interface a moment to show the restart notice. The
// person can still cancel meanwhile; then it returns false.
func (u *updateRun) showRestart(ctx context.Context) bool {
	u.emit("launching", nil)
	timer := time.NewTimer(800 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// finish comes after the caller has released its lock and files: only then can
// the orchestrator take the outcome as proof that nothing of the attempt is left.
func (u *updateRun) finish() {
	finishUpdateDownload(u.id)
	if u.observe != nil && u.outcome != "" {
		u.observe(u.outcome, u.detail)
	}
}
