// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

const hostedStructuredContract = "json-schema/1"

// The pinned native JSON-schema converter requires every pattern to be
// anchored. The selector's host-owned \S predicate is intentionally unanchored
// (contains a non-whitespace character). Keep min/maxLength in the grammar,
// omit only that known unsupported predicate, and enforce the original exact
// schema on the completed response before publishing any bytes or memory write.
// Never silently weaken an unknown/future predicate.
func hostedNativeStructuredSchema(output StructuredOutput) (json.RawMessage, error) {
	if err := validateStructuredOutput(output); err != nil {
		return nil, err
	}
	if output.Contract != StructuredOutputMemoryFirstNoteSelection {
		return output.Schema, nil
	}
	var schema map[string]interface{}
	if err := json.Unmarshal(output.Schema, &schema); err != nil {
		return nil, err
	}
	properties, _ := schema["properties"].(map[string]interface{})
	reason, _ := properties["reason"].(map[string]interface{})
	if reason["pattern"] != `\S` {
		return nil, fmt.Errorf("unsupported native structured-output predicate")
	}
	delete(reason, "pattern")
	return json.Marshal(schema)
}

func (p *hostedChatProvider) ValidateStructuredOutput(_ context.Context, output StructuredOutput) error {
	return validateStructuredOutput(output)
}

func (p *hostedChatProvider) StreamStructuredCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, output StructuredOutput, onDelta func(string)) (CompletionResult, error) {
	if err := p.ValidateStructuredOutput(ctx, output); err != nil {
		return CompletionResult{}, err
	}
	return p.streamCompletionProfile(ctx, system, msgs, profile, &output, onDelta)
}

// A schema must never be silently ignored by an older worker. Qualify the
// current engine epoch immediately before generate and again after recovery;
// requestRetryBusyForEpoch refuses dispatch if that worker has been replaced.
func (p *hostedChatProvider) requireStructuredEpoch(ctx context.Context, epoch uint64) error {
	_, err := p.qualifyGenerationEpoch(ctx, epoch, true, false)
	return err
}

// Prefix snapshots are optional acceleration. An older qualified engine can
// still perform a clean generation, but must never receive an ignored cache
// policy that could reuse a private tail from another logical session.
func (p *hostedChatProvider) qualifyGenerationEpoch(ctx context.Context, epoch uint64, structured, prefix bool) (bool, error) {
	if !structured && !prefix {
		return false, nil
	}
	raw, err := p.host.requestRetryBusyForEpoch(ctx, 15*time.Second, epoch, "capabilities", map[string]interface{}{}, nil)
	if err != nil {
		return false, err
	}
	var capabilities struct {
		Features struct {
			StructuredOutput string `json:"structuredOutput"`
			PrefixCache      string `json:"prefixCache"`
		} `json:"features"`
	}
	if json.Unmarshal(raw, &capabilities) != nil {
		if structured {
			return false, fmt.Errorf("invalid built-in engine structured-output capabilities")
		}
		return false, fmt.Errorf("invalid built-in engine capabilities")
	}
	if structured && capabilities.Features.StructuredOutput != hostedStructuredContract {
		return false, fmt.Errorf("the built-in engine does not support the required structured-output contract")
	}
	return prefix && capabilities.Features.PrefixCache == PrefixCacheVersion, nil
}
