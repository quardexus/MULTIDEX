// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"
)

const agyStartupRetries = 2

// agyRetryFailure requires an authoritative refusal and natural process exit.
// Accepted input may only continue in its confirmed native session; it must
// never be resent. Neither path replays a host turn or completed tool.
type agyRetryFailure struct {
	cause          error
	reason         string
	afterInit      bool
	continueNative bool
}

func (e *agyRetryFailure) Error() string { return e.cause.Error() }
func (e *agyRetryFailure) Unwrap() error { return e.cause }

func (p *cliProvider) execCLI(ctx context.Context, inv cliInvocation, onDelta func(string)) (cliOutcome, error) {
	wait := p.retryWait
	if wait == nil {
		wait = waitProviderRetry
	}
	noticed := false
	nativeRetry := false
	defer func() {
		if noticed {
			p.reportProgress(GenerationProgress{})
		}
	}()
	for retries := 0; ; retries++ {
		out, err := p.execCLIOnce(ctx, inv, onDelta)
		out.nativeRetry = nativeRetry
		var startup *agyRetryFailure
		if !errors.As(err, &startup) {
			return out, err
		}
		limit, delay := agyStartupRetryPlan(startup.reason, retries)
		if retries >= limit {
			return out, &ProviderRetryExhaustedError{Cause: err, Reason: startup.reason, Attempts: retries + 1}
		}
		if ctx.Err() != nil {
			return out, fmt.Errorf("%s: %w", p.name, ctx.Err())
		}
		// Files, model, policy and native ID stay fixed. Accepted input gets
		// only a continuation note; a proven refusal reuses the current input.
		if startup.continueNative {
			inv, err = agyRetryContinuation(inv)
			if err != nil {
				return out, err
			}
		}
		nativeRetry = nativeRetry || startup.afterInit
		out.nativeRetry = nativeRetry
		log.Printf("agy: %s; retrying pending call (%d/%d) after %s", startup.reason, retries+1, limit, delay)
		noticed = true
		p.reportProgress(GenerationProgress{Phase: ProgressPhaseProviderRetry, Retry: &ProviderRetryNotice{
			Reason: startup.reason, Attempt: retries + 1, Limit: limit, DelayMS: delay.Milliseconds(),
		}})
		if waitErr := wait(ctx, delay); waitErr != nil {
			return out, fmt.Errorf("%s: %w", p.name, waitErr)
		}
		if ctx.Err() != nil {
			return out, fmt.Errorf("%s: %w", p.name, ctx.Err())
		}
		if startup.afterInit && inv.native != nil {
			inv.native.restartRetryAttempt()
		}
		p.reportProgress(GenerationProgress{})
	}
}

func agyStartupRetryPlan(reason string, retries int) (int, time.Duration) {
	if reason == "eligibility_unavailable" || reason == "service_unavailable" {
		// Three retries (2, 4, 8 seconds), then surface the final failure.
		// One budget belongs to this invocation even if the error kind changes.
		return 3, 2 * time.Second * time.Duration(1<<min(retries, 2))
	}
	return agyStartupRetries, time.Duration(retries+1) * time.Second
}

func agyEligibilityReason(message string) string {
	if strings.HasPrefix(message, "Eligibility check failed: failed to get profile picture: Get \"https://lh3.googleusercontent.com/") &&
		strings.HasSuffix(message, "\": net/http: TLS handshake timeout") {
		return "eligibility_tls"
	}
	message = strings.TrimPrefix(message, "failed to send message: send failed; already reported to the user: ")
	if strings.TrimSuffix(message, ".") == "Eligibility check failed: UNAVAILABLE (code 503): The service is currently unavailable" {
		return "eligibility_unavailable"
	}
	return ""
}

func agyUnsubmittedUnavailable(message string) bool {
	return strings.HasPrefix(message, "failed to send message: send failed; already reported to the user: ") &&
		agyEligibilityReason(message) == "eligibility_unavailable"
}

// The ordinary startup failure must be the sole stdout event. A known
// SendUserMessage eligibility refusal may additionally follow one init, but
// then execCLI requires a confirmed resume of the exact same native session.
// Any input, output, action, unknown event or nonzero usage forbids replay.
type agyStartupWatch struct {
	seen, eligible          bool
	initialized, identified bool
}

func (w *agyStartupWatch) observe(line []byte) {
	if w.seen {
		w.eligible = false
		return
	}
	var event struct {
		Event          string `json:"event"`
		ConversationID string `json:"conversation_id"`
		Result         struct {
			Status         string            `json:"status"`
			ConversationID string            `json:"conversation_id"`
			Response       string            `json:"response"`
			Structured     json.RawMessage   `json:"structured_output"`
			Denied         []json.RawMessage `json:"denied_actions"`
			NumTurns       int               `json:"num_turns"`
			Usage          json.RawMessage   `json:"usage"`
		} `json:"result"`
	}
	if json.Unmarshal(line, &event) != nil {
		w.seen = true
		return
	}
	if event.Event == "init" && !w.initialized {
		w.initialized = true
		return
	}
	w.seen = true
	r := event.Result
	w.identified = event.ConversationID != "" || r.ConversationID != ""
	w.eligible = event.Event == "result" && r.Status == "ERROR" && r.Response == "" && !presentJSON(r.Structured) &&
		len(r.Denied) == 0 && r.NumTurns == 0 && agyStartupZeroUsage(r.Usage)
}

func agyStartupZeroUsage(raw json.RawMessage) bool {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return true
	}
	var counts map[string]json.RawMessage
	if json.Unmarshal(raw, &counts) != nil {
		return false
	}
	for name, value := range counts {
		switch name {
		case "input_tokens", "output_tokens", "thinking_tokens", "cache_read_tokens", "total_tokens":
		default:
			return false
		}
		var count *float64
		if json.Unmarshal(value, &count) != nil || count == nil || *count != 0 {
			return false
		}
	}
	return true
}

func (w *agyStartupWatch) retryable(result *agyResultError, waitErr error, stopped bool) bool {
	if !w.eligible || result == nil || result.status != "ERROR" || stopped || agyEligibilityReason(result.message) == "" {
		return false
	}
	if (w.initialized || w.identified) && (!w.initialized || !agyUnsubmittedUnavailable(result.message)) {
		return false
	}
	// AGY documents exit 3 for a terminal runtime error. A crash, shutdown
	// timeout, missing terminal or arbitrary stderr message is never retried.
	var exit *exec.ExitError
	return waitErr == nil || errors.As(waitErr, &exit) && exit.ExitCode() == 3
}
