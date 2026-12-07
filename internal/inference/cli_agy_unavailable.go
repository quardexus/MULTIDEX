// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/quardexus/agentkit"
)

var agyAPIUnavailable = regexp.MustCompile(`^API error \(attempt [1-9][0-9]*\): UNAVAILABLE \(code 503\): The service is currently unavailable\.?$`)

const agyUnavailableContinueNote = "[Multidex service continuation] The provider temporarily failed before producing a response or executing tools for the last accepted input. Continue that pending response in this exact conversation under the same instructions. The input and earlier tool results are already present: do not repeat user messages, completed actions or tool calls."

// Read only the authoritative ERROR cause, never assistant text or a generic
// stderr substring. A 503 is a service failure, not a usage limit.
func agyUnavailableReason(message string) string {
	if agyEligibilityReason(message) == "eligibility_unavailable" {
		return "eligibility_unavailable"
	}
	if agyAPIUnavailable.MatchString(strings.TrimSpace(message)) {
		return "service_unavailable"
	}
	return ""
}

func agyUnavailableContinuation(watch *cliQuotaWatch, inv cliInvocation, result *agyResultError, waitErr error, stopped bool, diagnostic string) string {
	if watch == nil || result == nil || result.status != "ERROR" || inv.native == nil || inv.agyRetryPrompt == "" {
		return ""
	}
	reason := agyUnavailableReason(agyUnavailableCause(watch.agyError, diagnostic))
	if reason == "" || watch.retryMode(inv.native, waitErr, stopped, diagnostic) != "continue" || len(inv.native.pending) != 0 ||
		agentkit.ClassifySessionFailure(inv.native.kind, diagnostic, inv.native.observer.IDs(), inv.native.boundID()) != nil {
		return ""
	}
	return reason
}

// A missing result.error may be supplied by AGY's structured diagnostic.
// Plain stderr text, duplicate or conflicting diagnostics never grant retry.
func agyUnavailableCause(resultError, diagnostic string) string {
	seen := false
	for _, line := range strings.Split(diagnostic, "\n") {
		raw, ok := strings.CutPrefix(strings.TrimSpace(line), "AGY_ERROR: ")
		if !ok {
			continue
		}
		var entry struct {
			ShortError string `json:"short_error"`
		}
		if seen || json.Unmarshal([]byte(raw), &entry) != nil || entry.ShortError == "" ||
			resultError != "" && strings.TrimSpace(resultError) != strings.TrimSpace(entry.ShortError) {
			return ""
		}
		seen, resultError = true, entry.ShortError
	}
	return resultError
}

func agyRetryContinuation(inv cliInvocation) (cliInvocation, error) {
	// This path is reached only after the raw-stream proof and natural exit.
	// Private input copies and schema remain alive until this logical call ends.
	if err := validateAntigravityIntake(inv.agyRetryPrompt); err != nil {
		return inv, err
	}
	input, err := agyStreamInput(inv.agyRetryPrompt)
	if err != nil {
		return inv, fmt.Errorf("encode Antigravity continuation: %w", err)
	}
	inv.stdin = input
	if !inv.native.resume {
		inv.args = append(append([]string(nil), inv.args...), "--conversation", inv.native.boundID())
		inv.native.resume = true
	}
	return inv, nil
}
