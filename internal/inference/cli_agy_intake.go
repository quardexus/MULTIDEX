// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import "fmt"

// AntigravityIntakeError proves that the adapter rejected this assembled input
// locally, before dispatch. Callers must still check the native attempt's
// delivery and identity receipt before deciding whether a session is reusable.
type AntigravityIntakeError struct {
	Bytes int
	Limit int
}

func (e *AntigravityIntakeError) Error() string {
	return fmt.Sprintf("antigravity_input_too_large: input=%d limit=%d bytes; the assembled message exceeds Multidex's safe Antigravity CLI intake limit. This transport limit is separate from the model's token context window. No input was sent; reduce this message before retrying", e.Bytes, e.Limit)
}

func validateAntigravityIntake(content string) error {
	if size := len(content); size > AntigravityIntakeBytes {
		return &AntigravityIntakeError{Bytes: size, Limit: AntigravityIntakeBytes}
	}
	return nil
}
