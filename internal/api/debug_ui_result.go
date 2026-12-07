// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import "log"

type debugToolResult struct {
	OK     bool        `json:"ok"`
	Result interface{} `json:"result,omitempty"`
	Error  string      `json:"error,omitempty"`
	// TimedOut marks a host call the platform stopped waiting for. The call
	// may still be running, so a state-changing tool that timed out counts as
	// executed and must not be repeated.
	TimedOut bool `json:"-"`
	// MayHaveExecuted is supplied by the host for an uncertain failed call.
	MayHaveExecuted bool `json:"-"`
}

func traceDebugUI(windowID, event string, details map[string]interface{}) {
	if !debugLogCapturing.Load() {
		return
	}
	log.Printf("DOM diagnostic window=%s event=%s details=%v", windowID, event, details)
}
