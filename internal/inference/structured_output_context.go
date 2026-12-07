// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"strings"
	"time"
)

// The native grammar enforces shape and nonempty references. The checkpoint
// validator still owns UTF-8 byte limits, source ownership, unique refs, the
// exact sorted assertion-ref union and the requirement for an actual assertion.
const contextSummaryRefArray = `{"type":"array","minItems":1,"maxItems":8,"items":{"type":"string","minLength":1,"maxLength":4096}}`

const contextSummaryAssertionSchema = `{"type":"object","additionalProperties":false,"properties":{"text":{"type":"string","minLength":1,"maxLength":1024},"refs":` + contextSummaryRefArray + `},"required":["text","refs"]}`

const contextSummaryOutputSchema = `{"type":"object","additionalProperties":false,"properties":{"schema":{"type":"string","const":"mdx-context-summary/1"},"objective":{"type":"string","minLength":1,"maxLength":2048},"constraints":{"type":"array","maxItems":16,"items":` + contextSummaryAssertionSchema + `},"facts":{"type":"array","maxItems":32,"items":` + contextSummaryAssertionSchema + `},"decisions":{"type":"array","maxItems":16,"items":` + contextSummaryAssertionSchema + `},"unfinished":{"type":"array","maxItems":16,"items":` + contextSummaryAssertionSchema + `},"refs":` + contextSummaryRefArray + `},"required":["schema","objective","constraints","facts","decisions","unfinished","refs"]}`

// SupportsContextSummaryStructuredOutput is a bounded, read-only preflight for
// an optional improvement to the existing strict-prompt checkpoint path. It
// never generates or retries a model response. Unknown/unavailable transports
// keep that path, whose checkpoint validator still rejects malformed summaries.
func (r *Registry) SupportsContextSummaryStructuredOutput(ctx context.Context, providerID, model string) bool {
	kind, _, ok := strings.Cut(providerID, ":")
	if !ok || kind != "api" && kind != "local" {
		// Bonsai's json-schema/1 relay currently accepts only mdx_memory_* names.
		// That feature alone does not qualify the new context-summary contract.
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	provider, err := r.Resolve(ctx, providerID, model)
	if err != nil || ctx.Err() != nil {
		return false
	}
	output, err := StructuredOutputForContract(StructuredOutputContextSummary)
	if err != nil {
		return false
	}
	switch provider := provider.(type) {
	case *openAIProvider:
		// Uses the existing recognized LM Studio capability boundary, including
		// Gemma; generic OpenAI-compatible endpoints retain their ordinary wire.
		return provider.ValidateStructuredOutput(ctx, *output) == nil
	case *ollamaProvider:
		return provider.ValidateStructuredOutput(ctx, *output) == nil
	default:
		return false
	}
}
