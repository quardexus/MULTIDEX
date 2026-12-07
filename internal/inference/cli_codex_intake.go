// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"fmt"
	"unicode/utf8"
)

// CodexIntakeCharacters is the app-server's aggregate text limit for one
// turn/start or turn/steer input, counted as Unicode scalar values, not UTF-8
// bytes, UTF-16 code units, JSON size, or the model's context-token window.
// Codex sums every text item; splitting the same input cannot evade this cap.
const CodexIntakeCharacters = 1 << 20

// CodexIntakeError proves that the adapter rejected an oversized input before
// dispatch. It must never stand in for an ambiguous transport failure.
type CodexIntakeError struct {
	Characters int
	Limit      int
}

func (e *CodexIntakeError) Error() string {
	return fmt.Sprintf("codex_input_too_large: input=%d limit=%d Unicode characters; the assembled input exceeds Codex's per-turn intake limit. No input was sent; reduce the supplied context before retrying", e.Characters, e.Limit)
}

// CodexBootstrapCharacters measures the exact bootstrap renderer, including
// merged consecutive roles and transcript labels. A managed root travels in
// the separate instruction slot and does not consume the user-input limit.
func CodexBootstrapCharacters(system string, messages []Message, managed bool) int {
	return utf8.RuneCountInString(codexBootstrapText(system, messages, managed))
}

// CodexDeltaCharacters measures only newly appended content and its blank-line
// separators. Retained native history is not part of a resume/steer input.
func CodexDeltaCharacters(messages []Message) int {
	return utf8.RuneCountInString(nativeDeltaText(messages))
}

func codexBootstrapText(system string, messages []Message, managed bool) string {
	if managed {
		system = ""
	}
	return initialCLIPrompt(system, mergeConsecutiveRoles(messages))
}

func codexNativeInput(system string, messages []Message, native NativeSessionRequest, managed bool, action string) string {
	if action == NativeActionResume && !native.RetryBootstrap {
		return nativeDeltaText(native.Delta)
	}
	if action == NativeActionCreate && !native.RetryBootstrap && len(native.BootstrapMessages) != 0 {
		messages = native.BootstrapMessages
	}
	return codexBootstrapText(system, messages, managed)
}

func validateCodexIntake(text string) error {
	characters := utf8.RuneCountInString(text)
	if characters > CodexIntakeCharacters {
		return &CodexIntakeError{Characters: characters, Limit: CodexIntakeCharacters}
	}
	return nil
}
