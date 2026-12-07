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
	"syscall"
	"time"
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
	msg := strings.TrimSpace(string(body))
	var wrapped struct {
		Error json.RawMessage `json:"error"`
	}
	code := ""
	if json.Unmarshal(body, &wrapped) == nil && rawPresent(wrapped.Error) {
		msg = sseErrorMessage(wrapped.Error)
		code = providerErrorCode(wrapped.Error)
	}
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return &providerFailure{
		message: fmt.Sprintf("%s: HTTP %d: %s", who, status, msg),
		status:  status, code: code, retryAfter: providerRetryAfter(retryAfter),
		transient: transientProviderStatus(status, code),
	}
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

func providerRetryWait(err error, retries int) (time.Duration, bool) {
	var failure *providerFailure
	if retries >= 1 || isDispatchRecordError(err) || !errors.As(err, &failure) || !failure.transient || failure.retryAfter > maxProviderRetryDelay {
		return 0, false
	}
	return max(providerRetryDelay, failure.retryAfter), true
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
