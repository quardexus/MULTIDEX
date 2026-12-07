// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"regexp"
	"strings"
	"time"
)

var agyQuotaDuration = regexp.MustCompile(`^(?:[0-9]+h)?(?:[0-9]+m)?(?:[0-9]+s)?$`)

// This vocabulary is used only inside a provider-owned error envelope. Match
// the complete diagnostic, never an assistant quote or a substring in prose.
func agyIndividualQuota(message string, observed time.Time) *CLIQuotaError {
	const reached = "individual quota reached."
	const upgrade = "please upgrade your subscription to increase your limits."
	if message == reached {
		return &CLIQuotaError{Kind: "quota"}
	}
	rest, ok := strings.CutPrefix(message, reached+" ")
	if !ok {
		return nil
	}
	if rest == upgrade {
		return &CLIQuotaError{Kind: "quota"}
	}
	rest = strings.TrimPrefix(rest, upgrade+" ")
	reset, ok := strings.CutPrefix(rest, "resets in ")
	if !ok || !strings.HasSuffix(reset, ".") || strings.ContainsAny(reset, "\r\n") {
		return nil
	}
	q := &CLIQuotaError{Kind: "quota"}
	value := strings.TrimSuffix(reset, ".")
	// Keep the quota classification if a future CLI changes its reset format,
	// but do not invent a date from malformed, localized or overflowing text.
	if len(value) == 0 || len(value) > 64 || !agyQuotaDuration.MatchString(value) {
		return q
	}
	if delay, err := time.ParseDuration(value); err == nil && delay > 0 {
		resetAt := observed.Add(delay).UTC()
		q.ResetAt = &resetAt
	}
	return q
}
