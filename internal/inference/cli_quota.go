// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// CLIQuotaError describes an authoritative failed CLI turn, not assistant text
// or a warning that the account is merely approaching its limit. RetryMode is
// empty unless the transport proved that the same native session can safely
// accept either the rejected input (unsubmitted) or a continuation (continue).
type CLIQuotaError struct {
	Cause     error
	Kind      string
	ResetAt   *time.Time
	RetryMode string
}

func (e *CLIQuotaError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "CLI quota limit"
}
func (e *CLIQuotaError) Unwrap() error { return e.Cause }

// CLIQuotaFromError rejects additional failures anywhere in the error chain.
// A cleanup/storage error or cancellation must never authorize an auto-resume.
func CLIQuotaFromError(err error) *CLIQuotaError {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	var quota *CLIQuotaError
	for depth := 0; err != nil && depth < 64; depth++ {
		if q, ok := err.(*CLIQuotaError); ok {
			if quota != nil {
				return nil
			}
			quota = q
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			causes := joined.Unwrap()
			if len(causes) != 1 {
				return nil
			}
			err = causes[0]
		} else {
			err = errors.Unwrap(err)
		}
	}
	if err != nil {
		return nil
	}
	return quota
}

// Only callers selecting provider-owned error fields may use this decoder.
// Reset times use absolute wire values or AGY's exact relative h/m/s format.
// Localized "try at 5pm" prose is not a reliable time in the user's timezone.
func decodeCLIQuota(raw json.RawMessage) *CLIQuotaError {
	return decodeCLIQuotaAt(raw, time.Now())
}

func decodeCLIQuotaAt(raw json.RawMessage, observed time.Time) *CLIQuotaError {
	if message := jsonString(raw); message != "" {
		return cliQuotaMessageAt(message, observed)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	kind := ""
	for _, name := range []string{"codexErrorInfo", "code", "type", "status", "api_error_status"} {
		code := strings.ToLower(jsonString(fields[name]))
		switch code {
		case "usagelimitexceeded", "usage_limit_exceeded", "usage_limit_reached":
			kind = "usage_limit"
		case "quota_exceeded", "quota_error", "insufficient_quota", "insufficient_credits", "billing_hard_limit_reached":
			kind = "quota"
		case "ratelimitexceeded", "rate_limit_error", "rate_limit_exceeded", "rate_limit", "resource_exhausted":
			kind = "rate_limit"
		}
		if string(fields[name]) == "429" {
			kind = "rate_limit"
		}
		if kind != "" {
			break
		}
	}
	q := cliQuotaMessageAt(jsonString(fields["message"]), observed)
	if q == nil {
		q = cliQuotaMessageAt(jsonString(fields["short_error"]), observed)
	}
	if kind != "" {
		if q == nil {
			q = &CLIQuotaError{}
		}
		q.Kind = kind
	}
	if q != nil {
		if absolute := cliQuotaReset(fields); absolute != nil {
			q.ResetAt = absolute
		}
	}
	return q
}

func cliQuotaMessage(message string) *CLIQuotaError {
	return cliQuotaMessageAt(message, time.Now())
}

func cliQuotaMessageAt(message string, observed time.Time) *CLIQuotaError {
	message = strings.TrimSpace(strings.ReplaceAll(message, "’", "'"))
	message = strings.TrimPrefix(message, "failed to send message: send failed; already reported to the user: ")
	if body, ok := strings.CutPrefix(message, "API Error: 429 "); ok {
		var envelope struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal([]byte(body), &envelope) == nil {
			if q := decodeCLIQuotaAt(envelope.Error, observed); q != nil {
				return q
			}
		}
		return &CLIQuotaError{Kind: "rate_limit"}
	}
	lower := strings.ToLower(message)
	if q := agyIndividualQuota(lower, observed); q != nil {
		return q
	}
	switch {
	case strings.HasPrefix(lower, "you've hit your usage limit."), strings.HasPrefix(lower, "you've hit your usage limit for "),
		strings.HasPrefix(lower, "you've hit your limit · resets "), strings.HasPrefix(lower, "you've hit your session limit · resets "), lower == "usage limit exceeded", lower == "usage limit reached":
		return &CLIQuotaError{Kind: "usage_limit"}
	case lower == "quota exhausted", strings.HasPrefix(lower, "model quota exhausted for "), lower == "model quota exhausted",
		lower == "quota exceeded. check your plan and billing details.", strings.HasPrefix(lower, "your workspace is out of credits."):
		return &CLIQuotaError{Kind: "quota"}
	case lower == "rate limit exceeded", lower == "rate limit reached", lower == "too many requests", lower == "api error: rate limit reached",
		strings.HasPrefix(lower, "resource_exhausted (code 429):"):
		return &CLIQuotaError{Kind: "rate_limit"}
	}
	return nil
}

func cliQuotaReset(fields map[string]json.RawMessage) *time.Time {
	for _, name := range []string{"resetsAt", "resetAt", "resets_at", "reset_at"} {
		raw := fields[name]
		var seconds int64
		if json.Unmarshal(raw, &seconds) == nil && seconds >= 946684800 && seconds <= 7258118400 {
			value := time.Unix(seconds, 0).UTC()
			return &value
		}
		if value, err := time.Parse(time.RFC3339, jsonString(raw)); err == nil {
			value = value.UTC()
			return &value
		}
	}
	return nil
}
