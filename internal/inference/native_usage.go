// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import "encoding/json"

// hostedCompletionUsage decodes only final counters reported by generate.
// The legacy usage.promptTokens counts only the final native prefill. The
// qualified prefix telemetry also reports tokens already in the native slot.
// Use agreeing final counters, never live progress, to recover full occupancy.
func hostedCompletionUsage(raw json.RawMessage, prefix *PrefixCacheTelemetry) *CompletionUsage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil
	}
	usage := &CompletionUsage{Source: "bonsai.generate", Precision: "reported", InputTokens: optionalUsageCount(fields["promptTokens"]), OutputTokens: optionalUsageCount(fields["completionTokens"])}
	if usage.InputTokens == nil && usage.OutputTokens == nil {
		return nil
	}
	if prefix != nil && prefix.valid() && usage.InputTokens != nil &&
		*usage.InputTokens == int64(prefix.EvaluatedPromptTokens) &&
		prefix.ReusedTokens <= prefix.PromptTokens &&
		prefix.EvaluatedPromptTokens == prefix.PromptTokens-prefix.ReusedTokens {
		total := int64(prefix.PromptTokens)
		usage.InputTokens = &total
		// A newly built static prefix, and the entire post-Stop replacement
		// prompt, were evaluated during this request even though the final
		// native completion reuses them. Do not count that work as savings.
		if prefix.EvaluatedPrefixTokens <= prefix.ReusedTokens {
			cached := int64(prefix.ReusedTokens - prefix.EvaluatedPrefixTokens)
			if prefix.ReplacementPrefill {
				cached = 0
			}
			uncached := total - cached
			usage.CacheReadTokens, usage.UncachedInputTokens = &cached, &uncached
		}
	}
	return usage
}
