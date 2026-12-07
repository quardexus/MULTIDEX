// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import "errors"

// ProviderRetryNotice is call-local presentation metadata. It is never input
// to the model, a new host turn, or permission to repeat a completed tool.
type ProviderRetryNotice struct {
	Reason  string `json:"reason"`
	Attempt int    `json:"attempt"`
	Limit   int    `json:"limit"`
	DelayMS int64  `json:"delay_ms"`
}

func (n *ProviderRetryNotice) Clone() *ProviderRetryNotice {
	if n == nil {
		return nil
	}
	clone := *n
	return &clone
}

// ProviderRetryExhaustedError preserves the original diagnostic while letting
// the host classify bounded retry exhaustion without losing the final error.
type ProviderRetryExhaustedError struct {
	Cause    error
	Reason   string
	Attempts int
}

func (e *ProviderRetryExhaustedError) Error() string { return e.Cause.Error() }
func (e *ProviderRetryExhaustedError) Unwrap() error { return e.Cause }

// IsProviderRetryExhaustion requires the retry failure to be the only cause.
// A joined cleanup/storage failure still needs the ordinary error presentation.
func IsProviderRetryExhaustion(err error) bool {
	for err != nil {
		if _, ok := err.(*ProviderRetryExhaustedError); ok {
			return true
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			causes := joined.Unwrap()
			if len(causes) != 1 {
				return false
			}
			err = causes[0]
			continue
		}
		err = errors.Unwrap(err)
	}
	return false
}

const ProgressPhaseProviderRetry = "provider_retry"
