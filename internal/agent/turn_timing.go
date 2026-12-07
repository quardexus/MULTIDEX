// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "time"

// elapsedTurnMS is wall time between durable lifecycle timestamps, including
// tools and (for recovery) downtime. It is never a sum of model-call durations.
// An absent or reversed clock observation stays unknown; zero is a valid value.
func elapsedTurnMS(accepted time.Time, finished *time.Time) *int64 {
	if accepted.IsZero() || finished == nil || finished.IsZero() || finished.Before(accepted) {
		return nil
	}
	value := finished.Sub(accepted).Milliseconds()
	return &value
}
