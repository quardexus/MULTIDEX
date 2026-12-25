// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// Only provider adapters mark a failure retryable. Arbitrary CLI/engine/tool
// error text must not cause another generation or duplicate an engine retry.
type providerFailure struct {
	message    string
	cause      error
	status     int
	code       string
	retryAfter time.Duration
	transient  bool
}

func (e *providerFailure) Error() string { return e.message }
func (e *providerFailure) Unwrap() error { return e.cause }

const providerRetryDelay = time.Second
const maxProviderRetryDelay = 5 * time.Second

func providerRetryAfter(value string) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && seconds > 0 {
		// A longer server wait makes this turn ineligible for the short retry;
		// never retry earlier than Retry-After or multiply an unbounded value.
		if seconds > int(maxProviderRetryDelay/time.Second) {
			return maxProviderRetryDelay + time.Second
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(when))
	}
	return 0
}

func providerErrorCode(raw json.RawMessage) string {
	var fields struct {
		Code json.RawMessage `json:"code"`
		Type json.RawMessage `json:"type"`
	}
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	codeValue := func(raw json.RawMessage) string {
		var value string
		if json.Unmarshal(raw, &value) == nil {
			return strings.ToLower(value)
		}
		if rawPresent(raw) {
			return string(raw) // Preserve non-string machine codes as opaque, unknown codes.
		}
		return ""
	}
	kind := codeValue(fields.Type)
	if permanentProviderCode(kind) {
		return kind
	}
	if code := codeValue(fields.Code); code != "" {
		return code
	}
	return kind
}

func permanentProviderCode(code string) bool {
	switch code {
	case "insufficient_quota", "insufficient_credits", "billing_hard_limit_reached", "quota_exceeded", "quota_error",
		"invalid_api_key", "authentication_error", "permission_error",
		"model_not_found", "not_found_error", "invalid_request_error", "content_policy_violation", "content_filter":
		return true
	}
	return false
}

func transientProviderStatus(status int, code string) bool {
	// Permanent errors win even if a proxy uses a transient HTTP status.
	if permanentProviderCode(code) {
		return false
	}
	if status >= 400 && status < 500 && status != 408 && status != 429 {
		return false
	}
	switch status {
	case 408, 500, 502, 503, 504, 529:
		return true
	}
	switch code {
	case "overloaded_error", "server_error", "internal_server_error", "temporarily_unavailable",
		"rate_limit_error", "rate_limit_exceeded":
		return true
	}
	return false
}

func newProviderAPIError(who string, status int, body []byte, retryAfter string) error {
	msg := string(body)
	var wrapped struct {
		Error json.RawMessage `json:"error"`
	}
	code := ""
	if json.Unmarshal(body, &wrapped) == nil && rawPresent(wrapped.Error) {
		msg = sseErrorMessage(wrapped.Error)
		code = providerErrorCode(wrapped.Error)
	}
	return &providerFailure{
		message: fmt.Sprintf("%s: HTTP %d: %s", who, status, shortProviderText(msg)),
		status:  status, code: code, retryAfter: providerRetryAfter(retryAfter),
		transient: transientProviderStatus(status, code),
	}
}

func shortProviderText(text string) string {
	const limit = 300
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}
	end := limit
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "…"
}

func providerStreamError(who string, raw json.RawMessage) error {
	code := providerErrorCode(raw)
	return &providerFailure{message: who + ": " + sseErrorMessage(raw), code: code,
		// An explicit stream error already ended this incomplete generation.
		// Uncoded errors share the existing one-retry budget; named errors keep
		// their classification, without interpreting provider-specific prose.
		transient: code == "" || transientProviderStatus(0, code)}
}

func providerTransportError(err error) error {
	if err == nil || isDispatchRecordError(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var networkError net.Error
	transient := errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		isPlatformConnectionReset(err) ||
		(errors.As(err, &networkError) && networkError.Timeout())
	if !transient {
		return err
	}
	return &providerFailure{message: err.Error(), cause: err, transient: true}
}

func incompleteProviderStream(message string) error {
	return &providerFailure{message: message, cause: io.ErrUnexpectedEOF, transient: true}
}

func providerRetryWait(err error) (time.Duration, bool) {
	var failure *providerFailure
	if isDispatchRecordError(err) || !errors.As(err, &failure) || !failure.transient || failure.retryAfter > maxProviderRetryDelay {
		return 0, false
	}
	return max(providerRetryDelay, failure.retryAfter), true
}

// retryBeforeAnswer repeats a call once when its provider failed for a moment.
// The first piece of the answer, thinking included, rules the repeat out.
func retryBeforeAnswer(ctx context.Context, progress func(GenerationProgress), onDelta func(string), call func(func(string)) (CompletionResult, error)) (CompletionResult, error) {
	var answered atomic.Bool
	observed := func(text string) {
		answered.Store(true)
		onDelta(text)
	}
	result, err := call(observed)
	delay, temporary := providerRetryWait(err)
	if !temporary || answered.Load() || ctx.Err() != nil {
		return result, err
	}
	report := func(value GenerationProgress) {
		if progress != nil {
			progress(value)
		}
	}
	report(GenerationProgress{Phase: ProgressPhaseProviderRetry, Retry: &ProviderRetryNotice{
		Reason: "service_unavailable", Attempt: 1, Limit: 1, DelayMS: delay.Milliseconds()}})
	defer report(GenerationProgress{})
	if waitProviderRetry(ctx, delay) != nil {
		return result, err
	}
	report(GenerationProgress{})
	return call(observed)
}

// A limited provider has the "Model call timeout" of its settings.
type limitedProvider interface{ callTimeout() time.Duration }

func (cfg ProviderConfig) callTimeout() time.Duration {
	return time.Duration(cfg.TimeoutSeconds) * time.Second
}

func (p *openAIProvider) callTimeout() time.Duration    { return p.cfg.callTimeout() }
func (p *ollamaProvider) callTimeout() time.Duration    { return p.cfg.callTimeout() }
func (p *anthropicProvider) callTimeout() time.Duration { return p.cfg.callTimeout() }

func callLimit(provider ChatProvider) time.Duration {
	if limited, ok := provider.(limitedProvider); ok {
		return limited.callTimeout()
	}
	return 0
}

func withCallLimit(ctx context.Context, provider ChatProvider) (context.Context, context.CancelFunc) {
	if limit := callLimit(provider); limit > 0 {
		return context.WithTimeout(ctx, limit)
	}
	return ctx, func() {}
}

type callLimitError struct {
	provider string
	limit    time.Duration
}

func (e *callLimitError) Error() string {
	return fmt.Sprintf("%s did not finish its answer within %s, the model call timeout set for this provider", e.provider, e.limit)
}

func waitProviderRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
