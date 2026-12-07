// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"fmt"
	"time"
)

// ContextInspection describes the complete caller-owned prompt before inference.
// Missing facts remain unknown. An estimated input count can guide proactive
// compaction, but must never be treated as proof of overflow or fit.
type ContextInspection struct {
	Capacity    *CallCapacity `json:"capacity,omitempty"`
	InputTokens *TokenFact    `json:"input_tokens,omitempty"`
}

// ContextInspector is an optional, read-only provider capability. It must not
// generate, load a model, change settings, acquire a generation slot, or truncate
// the request. Native agents retain ownership of their own context policy.
type ContextInspector interface {
	InspectContext(context.Context, Request) (ContextInspection, error)
}

func (r *Registry) InspectContext(ctx context.Context, request Request) (ContextInspection, error) {
	if err := ctx.Err(); err != nil {
		return ContextInspection{}, err
	}
	provider, err := r.Resolve(ctx, request.Provider, request.Model)
	if err != nil {
		return ContextInspection{}, err
	}
	if inspector, ok := provider.(ContextInspector); ok {
		return inspector.InspectContext(ctx, request)
	}
	return ContextInspection{}, nil
}

// ContextWindowError preserves the error format understood by the GUI and API.
// Construct it only from an authoritative token count and applied window.
type ContextWindowError struct {
	InputTokens   int64
	InputRelation string
	ContextWindow int64
}

func (e *ContextWindowError) Error() string {
	comparison := "="
	if e.InputRelation == "lower_bound" {
		comparison = ">="
	}
	return fmt.Sprintf("context_window_exceeded: input%s%d window=%d; the assembled request does not fit the loaded model context. Increase the loaded context or optimize this conversation before retrying", comparison, e.InputTokens, e.ContextWindow)
}

func (p *openAIProvider) InspectContext(ctx context.Context, request Request) (ContextInspection, error) {
	metadata, observed, until := p.lmStudioMetadata(ctx)
	if err := ctx.Err(); err != nil {
		return ContextInspection{}, err
	}
	capacity := &CallCapacity{ContextWindow: lmStudioContextFact(metadata, observed, until, time.Now())}
	if cap := profileMaxTokens(request.Profile, p.cfg.MaxTokens, 0); cap > 0 {
		source := "openai.request.max_tokens"
		if request.Effort != "" && isOfficialOpenAIUsageEndpoint(p.cfg.BaseURL) {
			source = "openai.request.max_completion_tokens"
		}
		capacity.OutputCap = &TokenFact{Tokens: int64(cap), Precision: "configured", Relation: "exact", Source: source}
	}
	result := ContextInspection{Capacity: capacity}
	if metadata.Recognized {
		check, _ := p.checkLMStudioContext(ctx, canonicalOpenAIWire(request.System, request.Messages, p.usesSystemAsUser()))
		if err := ctx.Err(); err != nil {
			return ContextInspection{}, err
		}
		if check != nil {
			at := time.Now().UnixMilli()
			// SDK pins a loaded instance for all three RPCs. These facts describe
			// this observation only; the transport checks again before dispatch.
			capacity.ContextWindow = &TokenFact{Tokens: check.Window, Precision: "reported", Relation: "exact", Source: "lmstudio.sdk.load.context_length", ObservedAtUnixMS: &at}
			result.InputTokens = &TokenFact{Tokens: check.Input, Precision: "reported", Relation: "exact", Source: "lmstudio.sdk.count_tokens", ObservedAtUnixMS: &at}
		}
	}
	if capacity.ContextWindow == nil && capacity.OutputCap == nil {
		result.Capacity = nil
	}
	return result, nil
}

func (p *hostedChatProvider) InspectContext(ctx context.Context, request Request) (ContextInspection, error) {
	if err := ctx.Err(); err != nil {
		return ContextInspection{}, err
	}
	capacity := p.capacityForProfile(request.Profile)
	result := ContextInspection{Capacity: capacity}
	if capacity == nil || capacity.ContextWindow == nil {
		return result, nil
	}
	// A deliberately cautious byte heuristic, including per-message allowance.
	// The actual template and tokenizer belong to the resident native runtime;
	// therefore this is an estimate, not a mathematical upper bound.
	tokens := int64(len(request.System)) + 64
	for _, message := range request.Messages {
		tokens += int64(len(message.Content)+len(message.Role)) + 32
	}
	result.InputTokens = &TokenFact{Tokens: tokens, Precision: "estimated", Relation: "estimate", Source: "bonsai.prompt.utf8_bytes_with_template_allowance"}
	return result, nil
}
