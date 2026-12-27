// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
)

// Observe the raw stream before its ordinary parser skips large or unfamiliar
// events. One bounded line is retained, so a hidden/oversized native action can
// never accidentally count as proof of an untouched turn.
type cliQuotaWatch struct {
	kind                          string
	line                          []byte
	oversized, unsafe             bool
	initialized, accepted, failed bool
	terminal                      bool
	unsubmitted                   bool
	quota, rate                   *CLIQuotaError
	// hostInput is the UUID of the one message sent over Claude's control
	// protocol, empty for a prompt sent as plain text.
	hostInput string
	handshake bool
	// Used by a separate 503 observer. Quota/fallback retain their existing
	// vocabulary; 503 continuation additionally requires one ordered input.
	agyContinuation bool
	agyError        string
}

type cliQuotaReader struct {
	io.Reader
	watch *cliQuotaWatch
	eof   bool
}

func (r *cliQuotaReader) Read(data []byte) (int, error) {
	// The ordinary parser may already have drained the pipe before returning
	// a provider error. Wait then closes it while the error-path drain starts.
	// Keep real EOF terminal: that later close cannot invalidate proven input.
	// Errors before EOF still mark the stream unsafe below.
	if r.eof {
		return 0, io.EOF
	}
	n, err := r.Reader.Read(data)
	r.watch.feed(data[:n])
	if err == io.EOF {
		r.eof = true
	}
	if err != nil {
		if len(r.watch.line) != 0 && !r.watch.oversized {
			r.watch.observe(r.watch.line)
		}
		r.watch.line = nil
		if err != io.EOF {
			r.watch.unsafe = true
		}
	}
	return n, err
}

func (w *cliQuotaWatch) feed(data []byte) {
	for len(data) != 0 {
		end := bytes.IndexByte(data, '\n')
		part := data
		if end >= 0 {
			part = data[:end]
		}
		limit := 64 << 10
		if w.hostInput != "" && !w.handshake {
			limit = 1 << 20 // the answer to the handshake lists every command
		}
		if len(w.line)+len(part) > limit {
			w.oversized, w.unsafe, w.line = true, true, nil
		} else if !w.oversized {
			w.line = append(w.line, part...)
		}
		if end < 0 {
			return
		}
		if !w.oversized {
			w.observe(w.line)
		}
		w.line, w.oversized = nil, false
		data = data[end+1:]
	}
}

func (w *cliQuotaWatch) observe(line []byte) {
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	var frame map[string]json.RawMessage
	if json.Unmarshal(line, &frame) != nil || w.terminal {
		w.unsafe = true
		return
	}
	switch w.kind {
	case "codex":
		switch jsonString(frame["type"]) {
		case "thread.started":
			w.unsafe = w.unsafe || w.initialized
			w.initialized = true
		case "turn.started":
			w.unsafe = w.unsafe || w.accepted || !w.initialized
			w.accepted = true
		case "error": // A reconnect notice is not a failed turn.
		case "turn.failed":
			w.terminal, w.failed = true, true
			w.quota = decodeCLIQuota(frame["error"])
		case "turn.completed":
			w.terminal = true
		default:
			w.unsafe = true
		}
	case "claude":
		switch jsonString(frame["type"]) {
		case "control_response":
			var answer struct {
				Response struct {
					RequestID string `json:"request_id"`
					Subtype   string `json:"subtype"`
				} `json:"response"`
			}
			w.unsafe = w.unsafe || w.hostInput == "" || w.handshake || json.Unmarshal(line, &answer) != nil ||
				answer.Response.RequestID != claudeInitializeRequest || answer.Response.Subtype != "success"
			w.handshake = true
		case "user":
			// --replay-user-messages repeats the host's own input.
			w.unsafe = w.unsafe || w.hostInput == "" || jsonString(frame["uuid"]) != w.hostInput || presentJSON(frame["parent_tool_use_id"])
		case "system":
			if jsonString(frame["subtype"]) == "api_retry" {
				break // the request failed before any answer
			}
			if jsonString(frame["subtype"]) == "status" && !presentJSON(frame["compact_result"]) && !presentJSON(frame["compact_error"]) &&
				(!presentJSON(frame["status"]) || jsonString(frame["status"]) == "requesting") {
				break
			}
			if jsonString(frame["subtype"]) != "init" || w.initialized {
				w.unsafe = true
			}
			w.initialized = true
		case "assistant":
			// Claude emits provider-created API diagnostics as a synthetic
			// assistant record. Its text is never used to classify the failure;
			// an authoritative failed result must still follow it.
			w.unsafe = w.unsafe || !claudeQuotaErrorNotice(frame)
		case "rate_limit_event":
			var info map[string]json.RawMessage
			if json.Unmarshal(frame["rate_limit_info"], &info) == nil {
				w.rate = nil
				if jsonString(info["status"]) == "rejected" {
					w.rate = &CLIQuotaError{Kind: "rate_limit", ResetAt: cliQuotaReset(info)}
					if jsonString(info["rateLimitType"]) != "" {
						w.rate.Kind = "usage_limit"
					}
				}
			}
		case "result":
			var result claudeResult
			if json.Unmarshal(line, &result) != nil || result.IsError == nil {
				w.unsafe = true
				return
			}
			w.terminal, w.failed = true, result.failure() != ""
			if w.failed {
				w.quota = decodeCLIQuota(line)
				if w.quota == nil {
					w.quota = cliQuotaMessage(result.failure())
				}
				if w.quota != nil && w.rate != nil {
					w.quota.Kind, w.quota.ResetAt = w.rate.Kind, w.rate.ResetAt
				}
			}
			var turns int
			w.accepted = json.Unmarshal(frame["num_turns"], &turns) == nil && turns == 1
			w.unsafe = w.unsafe || !cliQuotaZeroUsage(frame["usage"]) || presentJSON(frame["structured_output"]) ||
				presentJSON(frame["permission_denials"]) || presentJSON(frame["deferred_tool_use"]) || strings.HasPrefix(jsonString(frame["terminal_reason"]), "aborted")
			var origin struct {
				Kind string `json:"kind"`
			}
			if presentJSON(frame["origin"]) && (json.Unmarshal(frame["origin"], &origin) != nil || origin.Kind != "human") {
				w.unsafe = true
			}
		default:
			w.unsafe = true
		}
	case "agy":
		switch jsonString(frame["event"]) {
		case "init":
			w.unsafe = w.unsafe || w.initialized
			w.initialized = true
		case "step_update":
			var step map[string]json.RawMessage
			if json.Unmarshal(frame["step_update"], &step) == nil && jsonString(step["state"]) == "DONE" && !presentJSON(step["tool_info"]) && !presentJSON(step["subagent_info"]) && jsonString(step["tool_name"]) == "" {
				switch jsonString(step["step_type"]) {
				case "user_input":
					w.unsafe = w.unsafe || w.agyContinuation && (!w.initialized || w.accepted)
					w.accepted = true
				case "error_message":
					// A provider diagnostic is not model output or proof that
					// input was accepted. An ERROR terminal must still follow.
					w.unsafe = w.unsafe || !w.agyContinuation || !w.initialized || !w.accepted
				default:
					w.unsafe = true
				}
			} else {
				w.unsafe = true
			}
		case "result":
			var result map[string]json.RawMessage
			if json.Unmarshal(frame["result"], &result) != nil {
				w.unsafe = true
				return
			}
			w.terminal, w.failed = true, jsonString(result["status"]) == "ERROR"
			if w.agyContinuation {
				for _, field := range []string{"error", "response"} {
					var value string
					if raw := result[field]; len(raw) != 0 && json.Unmarshal(raw, &value) != nil {
						w.unsafe = true
					}
					if field == "error" {
						w.agyError = value
					}
				}
			}
			if w.failed {
				w.quota = decodeCLIQuota(result["error"])
				if w.quota != nil {
					if absolute := cliQuotaReset(result); absolute != nil {
						w.quota.ResetAt = absolute
					}
				}
				w.unsubmitted = strings.HasPrefix(jsonString(result["error"]), "failed to send message: send failed; already reported to the user: ")
			}
			w.unsafe = w.unsafe || jsonString(result["response"]) != "" || presentJSON(result["structured_output"]) || presentJSON(result["denied_actions"]) || !cliQuotaZeroUsage(result["usage"])
			if len(result["num_turns"]) != 0 {
				var turns *int
				if json.Unmarshal(result["num_turns"], &turns) != nil || turns == nil || *turns < 0 || *turns > 1 {
					w.unsafe = true
				}
				if turns == nil || *turns != 0 {
					w.unsubmitted = false
				}
			}
		default:
			w.unsafe = true
		}
	}
}

func claudeQuotaErrorNotice(frame map[string]json.RawMessage) bool {
	if jsonString(frame["error"]) != "rate_limit" || presentJSON(frame["parent_tool_use_id"]) {
		return false
	}
	var message struct {
		Model   string          `json:"model"`
		Role    string          `json:"role"`
		Usage   json.RawMessage `json:"usage"`
		Content []struct {
			Type string `json:"type"`
		} `json:"content"`
	}
	if json.Unmarshal(frame["message"], &message) != nil || message.Model != "<synthetic>" || message.Role != "assistant" ||
		!presentJSON(message.Usage) || !cliQuotaZeroUsage(message.Usage) || len(message.Content) == 0 {
		return false
	}
	for _, block := range message.Content {
		if block.Type != "text" {
			return false
		}
	}
	return true
}

func cliQuotaZeroUsage(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return true
	}
	var counts map[string]json.RawMessage
	if json.Unmarshal(raw, &counts) != nil {
		return false
	}
	for name, value := range counts {
		if name == "service_tier" || name == "inference_geo" {
			continue
		}
		var count float64
		if string(value) != "null" && json.Unmarshal(value, &count) == nil && count == 0 {
			continue
		}
		if len(value) != 0 && value[0] == '{' && cliQuotaZeroUsage(value) {
			continue
		}
		return false
	}
	return true
}

func (w *cliQuotaWatch) stderr(stderr string) {
	if w.kind != "agy" || !w.failed || w.quota != nil {
		return
	}
	for _, line := range strings.Split(stderr, "\n") {
		if raw, ok := strings.CutPrefix(strings.TrimSpace(line), "AGY_ERROR: "); ok {
			if w.quota != nil {
				w.unsafe = true
				return
			}
			w.quota = decodeCLIQuota([]byte(raw))
		}
	}
}

func cliQuotaNaturalExit(kind string, waitErr error) bool {
	if waitErr == nil {
		return true
	}
	for depth := 0; waitErr != nil && depth < 64; depth++ {
		if joined, ok := waitErr.(interface{ Unwrap() []error }); ok {
			if len(joined.Unwrap()) != 1 {
				return false
			}
			waitErr = joined.Unwrap()[0]
		} else if inner := errors.Unwrap(waitErr); inner != nil {
			waitErr = inner
		} else {
			break
		}
	}
	exit, ok := waitErr.(*exec.ExitError)
	return ok && (kind == "agy" && exit.ExitCode() == 3 || kind != "agy" && exit.ExitCode() == 1)
}

func (w *cliQuotaWatch) retryMode(native *nativeWatch, waitErr error, stopped bool, diagnostic string) string {
	if w.unsafe || !w.failed || !w.terminal || stopped || native == nil || native.err() != nil || native.forwarded || !cliQuotaNaturalExit(w.kind, waitErr) {
		return ""
	}
	confirmed := native.confirmed && len(native.observer.IDs()) > 0 && native.boundID() != ""
	if w.kind == "agy" && w.unsubmitted && !w.accepted && (confirmed || !w.initialized && native.preflightUnchanged(diagnostic)) {
		return "unsubmitted"
	}
	if w.initialized && w.accepted && confirmed {
		return "continue"
	}
	return ""
}

// The same bounded raw-stream observer can prove that a non-quota failure
// finished without hidden native actions. The cause need not be a usage limit;
// unfamiliar, truncated, partial, nonzero-usage or contradictory streams fail
// closed. Unlike retryMode this never authorizes resending input to that CLI.
func (w *cliQuotaWatch) failureSettled(native *nativeWatch, waitErr error, stopped bool) bool {
	return !w.unsafe && w.failed && w.terminal && !stopped && cliQuotaNaturalExit(w.kind, waitErr) &&
		(w.kind != "claude" || w.accepted) &&
		native != nil && native.err() == nil && !native.forwarded && native.confirmed && native.boundID() != "" && len(native.observer.IDs()) > 0
}
