// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
// Package inference owns provider transports and the native model host, independently of agent sessions.
package inference

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
)

type Message struct {
	Role        string       `json:"role"`
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

// Attachment names an immutable host-owned artifact. Only its manifest is
// serializable; Path is resolved by the owning session just before inference.
type Attachment struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	Path      string `json:"-"`
}

// ChatProvider is one way to talk to a model: an HTTP API or a local CLI agent.
type ChatProvider interface {
	// Label is the human-readable name shown in the picker.
	Label() string
	// Stream sends the conversation and streams assistant text through onDelta
	// (which may be called from another goroutine but never concurrently).
	// It returns the complete assistant reply.
	Stream(ctx context.Context, system string, msgs []Message, onDelta func(string)) (string, error)
}

// GenerationProfile lets code and repair calls use conservative sampling
// without changing the public ChatProvider contract used by CLI providers.
type GenerationProfile string

const (
	bonsaiBuiltinProviderID       = "builtin:q1"
	bonsaiBuiltinQ2ProviderID     = "builtin:q2"
	bonsai2BuiltinProviderID      = "builtin:v2_pq2"
	bonsai25PQ2BuiltinProviderID  = "builtin:v25_pq2"
	bonsai25PTQ1BuiltinProviderID = "builtin:v25_ptq1"

	ProfileChat GenerationProfile = "chat"
	// ProfileAgent is the measured starting profile for the rebuilt tool loop.
	// Existing public/module callers retain ProfileChat.
	ProfileAgent                GenerationProfile = "agent"
	ProfileAgentLoopRecovery    GenerationProfile = "agent_loop_recovery"
	ProfileAgentLoopRecoveryHot GenerationProfile = "agent_loop_recovery_hot"
	ProfileControl              GenerationProfile = "control"
	ProfileCode                 GenerationProfile = "code"
	ProfileRepair               GenerationProfile = "repair"
	ProfileMetaRepair           GenerationProfile = "meta_repair"
	ProfileIcon                 GenerationProfile = "icon"
	ProfileCompact              GenerationProfile = "compact"
	ProfileLoopRecovery         GenerationProfile = "loop_recovery"
	// ProfileLoopRecoveryHot is the second escalation step: the recovery retry
	// itself looped again, so sampling moves even further from the attractor.
	// Scoped to one logical answer — the next message starts back at its
	// requested profile.
	ProfileLoopRecoveryHot GenerationProfile = "loop_recovery_hot"

	// Includes any provider-side reasoning as well as the compact answer.
	compactOutputCap    = 4096
	metaRepairOutputCap = 4096
)

type profiledChatProvider interface {
	StreamProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (string, error)
}

// samplingIdentityProvider exposes the provider identity that actually owns
// the wire. A hosted legacy picker id may canonicalize to q1, so tracing the
// raw session id would otherwise disagree with the engine request.
type samplingIdentityProvider interface {
	samplingProviderID() string
}

func resolvedSamplingProviderID(providerID string, provider ChatProvider) string {
	if identified, ok := provider.(samplingIdentityProvider); ok {
		return identified.samplingProviderID()
	}
	return providerID
}

// CompletionResult preserves the provider's authoritative reason for ending a
// generation. Text is always visible assistant content; hidden reasoning is a
// separate side-channel and must never be placed here.
type CompletionResult struct {
	// ReportedModel is the last nonblank provider model label, not verified weights.
	// Empty means unreported; requested/configured names are never substituted.
	ReportedModel string
	Text          string
	FinishReason  string
	Usage         *CompletionUsage
	// PrefixCache is the built-in engine's validated prompt-reuse telemetry
	// for this call; nil for every other provider or an unqualified engine.
	PrefixCache *PrefixCacheTelemetry
}

// TokenFact is one evidence-backed token limit. Relation distinguishes an
// exact applied/reported value from a conservative lower bound. Observation
// timestamps are present only for runtime metadata with a bounded lifetime.
type TokenFact struct {
	Tokens           int64  `json:"tokens"`
	Precision        string `json:"precision"` // reported | configured | estimated (input inspection only)
	Relation         string `json:"relation"`  // exact | lower_bound | estimate (input inspection only)
	Source           string `json:"source"`
	ObservedAtUnixMS *int64 `json:"observed_at_ms,omitempty"`
	ValidUntilUnixMS *int64 `json:"valid_until_ms,omitempty"`
}

// CallCapacity contains only limits proven for one provider attempt. Missing
// fields stay unknown; zero is never used as a capacity sentinel on the wire.
type CallCapacity struct {
	ContextWindow *TokenFact `json:"context_window,omitempty"`
	OutputCap     *TokenFact `json:"output_cap,omitempty"`
}

// Metadata with an unexpected shape must not discard otherwise valid content.
func latestReportedModel(previous string, raw json.RawMessage) string {
	var model string
	if json.Unmarshal(raw, &model) == nil && strings.TrimSpace(model) != "" {
		return model
	}
	return previous
}

// CompletionUsage contains counters measured for this completed provider call.
// Nil means unreported or invalid, while a non-nil zero is an observed zero.
// InputTokens includes cached input; never add cache reads/writes to that total.
// UncachedInputTokens is populated only when the provider reports it separately.
// Durations use nanoseconds. PrefillDurationNS covers uncached input only.
// This is call-local result data, independent of live progress/reasoning sinks.
type CompletionUsage struct {
	Source              string `json:"source"`
	Precision           string `json:"precision,omitempty"`
	InputTokens         *int64 `json:"input_tokens,omitempty"`
	OutputTokens        *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens     *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens    *int64 `json:"cache_write_tokens,omitempty"`
	UncachedInputTokens *int64 `json:"uncached_input_tokens,omitempty"`
	PrefillDurationNS   *int64 `json:"prefill_duration_ns,omitempty"`
	DecodeDurationNS    *int64 `json:"decode_duration_ns,omitempty"`
	// ContextTokens is the context occupancy of the call's last model request,
	// for native sessions that report it; InputTokens may be a turn total.
	// ContextWindowTokens is that model's window, when the provider reports it.
	ContextTokens       *int64 `json:"context_tokens,omitempty"`
	ContextWindowTokens *int64 `json:"context_window_tokens,omitempty"`
}

// optionalUsageCount keeps wire absence/invalid values distinct from an
// explicitly reported zero. Parsing integers directly also rejects fractions
// and overflow without rounding an approximate JSON number into an exact count.
func optionalUsageCount(raw json.RawMessage) *int64 {
	var value *int64
	if json.Unmarshal(raw, &value) != nil || value == nil || *value < 0 {
		return nil
	}
	return value
}

// positiveUsageCount is optionalUsageCount for sizes, where zero means unknown.
func positiveUsageCount(raw json.RawMessage) *int64 {
	if value := optionalUsageCount(raw); value != nil && *value > 0 {
		return value
	}
	return nil
}

// completionChatProvider and profiledCompletionChatProvider are optional so
// existing CLI adapters keep the small public ChatProvider contract. HTTP
// and hosted runtimes implement them when their wire exposes a finish reason.
type completionChatProvider interface {
	StreamCompletion(ctx context.Context, system string, msgs []Message, onDelta func(string)) (CompletionResult, error)
}

type profiledCompletionChatProvider interface {
	StreamCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (CompletionResult, error)
}

// structuredCompletionChatProvider is deliberately private. Only adapters
// whose concrete wire can enforce the exact host-owned JSON Schema implement
// it; OpenAI-compatible naming alone is not capability evidence.
type structuredCompletionChatProvider interface {
	ValidateStructuredOutput(context.Context, StructuredOutput) error
	StreamStructuredCompletionProfile(context.Context, string, []Message, GenerationProfile, StructuredOutput, func(string)) (CompletionResult, error)
}

// messageBlockProvider asks the service not to flatten consecutive roles;
// the provider preserves each original message as a distinct content block.
type messageBlockProvider interface {
	preservesMessageBlocks()
}

func streamWithProfile(ctx context.Context, provider ChatProvider, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (string, error) {
	result, err := streamCompletionWithProfile(ctx, provider, system, msgs, profile, onDelta)
	return result.Text, err
}

func streamCompletionWithProfile(ctx context.Context, provider ChatProvider, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (CompletionResult, error) {
	return streamProviderCompletion(ctx, provider, system, msgs, profile, onDelta)
}
func streamProviderCompletion(ctx context.Context, provider ChatProvider, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (CompletionResult, error) {
	if profiled, ok := provider.(profiledCompletionChatProvider); ok {
		return profiled.StreamCompletionProfile(ctx, system, msgs, profile, onDelta)
	}
	if completion, ok := provider.(completionChatProvider); ok {
		return completion.StreamCompletion(ctx, system, msgs, onDelta)
	}
	if profiled, ok := provider.(profiledChatProvider); ok {
		text, err := profiled.StreamProfile(ctx, system, msgs, profile, onDelta)
		return CompletionResult{Text: text}, err
	}
	text, err := provider.Stream(ctx, system, msgs, onDelta)
	return CompletionResult{Text: text}, err
}

// RequestedTemperature describes the call-local sampling request, not a
// provider acknowledgement. Recovery presentation uses the same policy as wire input.
func RequestedTemperature(providerID string, profile GenerationProfile) float64 {
	temperature, _, _, _ := profileSamplingForProvider(providerID, profile)
	return temperature
}

func profileSampling(profile GenerationProfile) (temperature, topP float64, topK int, seed int64) {
	base, attempt := splitGenerationProfile(profile)
	switch base {
	case ProfileAgent:
		return 0.70, 0.95, 20, 0
	case ProfileAgentLoopRecovery:
		return 0.90, 0.97, 50, 0
	case ProfileAgentLoopRecoveryHot:
		return 1.10, 0.99, 80, 0
	case ProfileControl, ProfileCode:
		return 0.15, 0.80, 20, 424242
	case ProfileRepair, ProfileMetaRepair:
		return 0.05, 0.70, 10, 424242 + int64(attempt)
	case ProfileCompact:
		return 0.05, 0.70, 10, 424242 + int64(attempt)
	case ProfileLoopRecovery:
		return 0.65, 0.95, 50, 0
	case ProfileLoopRecoveryHot:
		// Hotter than the first recovery on every axis: a cycle that survived
		// 0.65 needs real distributional distance, not another nudge.
		return 0.90, 0.98, 80, 0
	case ProfileIcon:
		return 0.65, 0.90, 40, 7331
	default:
		// Routing and ordinary dialogue need enough variation to remain
		// natural, but 0.70 made small local models over-commit to examples and
		// wander after selecting an instruction branch. The benchmark's stable
		// middle profile keeps chat fluent while preserving the user's intent.
		return 0.30, 0.90, 40, 0
	}
}

// profileSamplingForProvider keeps the public/API provider presets stable and
// applies model-card sampling only to the bundled Bonsai runtimes. The original
// models use 0.70/0.95/20 for native thinking; Bonsai 2 and 2.5 use 1.00/0.95/20.
// Its safety retries must remain strictly hotter than that starting point on
// every sampling axis so a detected attractor is not retried with a narrower
// distribution. Constrained generation profiles retain the proven generic
// low-variance presets until they are measured independently.
func profileSamplingForProvider(providerID string, profile GenerationProfile) (temperature, topP float64, topK int, seed int64) {
	if isBonsai2Family(providerID) {
		base, _ := splitGenerationProfile(profile)
		switch base {
		case ProfileChat, ProfileAgent, ProfileControl, ProfileIcon:
			// Official Bonsai 2 and 2.5 cards: native thinking starts at 1.0/0.95/20.
			// Explicit call/context sampling overrides still apply downstream.
			_, _, _, seed := profileSampling(profile)
			return 1.00, 0.95, 20, seed
		case ProfileLoopRecovery, ProfileAgentLoopRecovery:
			return 1.10, 0.97, 50, 0
		case ProfileLoopRecoveryHot, ProfileAgentLoopRecoveryHot:
			return 1.25, 0.99, 80, 0
		default:
			return profileSampling(profile)
		}
	}
	// Bonsai 1 routes: the offered Q1 variant plus the retired Q2 id and the
	// legacy picker id that saved routes and the bridge may still carry. Do
	// not let a future, unrelated builtin inherit this model card merely
	// because it shares the builtin: namespace.
	switch providerID {
	case bonsaiBuiltinProviderID, bonsaiBuiltinQ2ProviderID, "builtin:bonsai":
	default:
		return profileSampling(profile)
	}
	base, _ := splitGenerationProfile(profile)
	switch base {
	case ProfileChat, ProfileControl, ProfileIcon:
		_, _, _, seed := profileSampling(profile)
		return 0.70, 0.95, 20, seed
	case ProfileLoopRecovery:
		return 0.85, 0.97, 50, 0
	case ProfileLoopRecoveryHot:
		return 1.00, 0.99, 80, 0
	default:
		return profileSampling(profile)
	}
}

func isBonsai2Family(providerID string) bool {
	switch providerID {
	case bonsai2BuiltinProviderID, bonsai25PQ2BuiltinProviderID, bonsai25PTQ1BuiltinProviderID:
		return true
	}
	return false
}

// builtinMinP: the Bonsai 2.5 files default min-p to 0.05, their model card asks for 0.
func builtinMinP(providerID string) (float64, bool) {
	switch providerID {
	case bonsai25PQ2BuiltinProviderID, bonsai25PTQ1BuiltinProviderID:
		return 0, true
	}
	return 0, false
}

// repairGenerationProfile carries the bounded repair-attempt index without
// widening the provider interfaces. Providers still see the ordinary repair
// policy, while profileSampling gives each attempt a reproducible, distinct
// seed (424242 + attempt). The plain ProfileRepair value remains attempt zero
// for compatibility with debug calls and older tests.
func repairGenerationProfile(attempt int) GenerationProfile {
	if attempt <= 0 {
		return ProfileRepair
	}
	return GenerationProfile(string(ProfileRepair) + ":" + strconv.Itoa(attempt))
}

// metaRepairGenerationProfile preserves the repair sampling/seed ladder while
// carrying a small output cap for the final exact metadata-only transaction.
func metaRepairGenerationProfile(attempt int) GenerationProfile {
	if attempt <= 0 {
		return ProfileMetaRepair
	}
	return GenerationProfile(string(ProfileMetaRepair) + ":" + strconv.Itoa(attempt))
}

// compactGenerationProfile gives each bounded schema retry a distinct,
// reproducible seed without changing the compact policy or output cap.
func compactGenerationProfile(attempt int) GenerationProfile {
	if attempt <= 0 {
		return ProfileCompact
	}
	return GenerationProfile(string(ProfileCompact) + ":" + strconv.Itoa(attempt))
}

func splitGenerationProfile(profile GenerationProfile) (GenerationProfile, int) {
	raw := string(profile)
	for _, base := range []GenerationProfile{ProfileRepair, ProfileMetaRepair, ProfileCompact} {
		prefix := string(base) + ":"
		if !strings.HasPrefix(raw, prefix) {
			continue
		}
		attempt, err := strconv.Atoi(strings.TrimPrefix(raw, prefix))
		if err != nil || attempt < 0 {
			return profile, 0
		}
		return base, attempt
	}
	return profile, 0
}

// Generation profiles tune sampling and output limits only. Reasoning belongs
// to the user's/provider's configuration, including on repairs and retries.
func profileMaxTokens(profile GenerationProfile, configured, fallback int) int {
	base, _ := splitGenerationProfile(profile)
	if configured <= 0 {
		if base == ProfileCompact {
			return compactOutputCap
		}
		if base == ProfileMetaRepair {
			return metaRepairOutputCap
		}
		return fallback
	}
	if base == ProfileCompact && configured > compactOutputCap {
		return compactOutputCap
	}
	if base == ProfileMetaRepair && configured > metaRepairOutputCap {
		return metaRepairOutputCap
	}
	return configured
}

// GenerationProgress is a provider-measured snapshot of one model call:
// which phase it is in and how fast that phase is moving. The built-in engine
// reports exact live counters; local API providers may report an explicitly
// estimated live decode rate and terminal-only authoritative counters. CLI
// agents report only ProgressPhaseCompacting (no counters) while their own
// native context compaction runs, and an empty phase once they move on. The
// built-in engine reports ProgressPhaseQueued (no counters) while a call waits
// for its single native slot, and an empty phase once dispatch begins. A safe
// provider startup retry reports ProgressPhaseProviderRetry with Retry metadata.
type GenerationProgress struct {
	Retry            *ProviderRetryNotice
	Phase            string  // "prefill" | "decode" | ProgressPhaseCompacting | ProgressPhaseQueued
	PromptProcessed  int     // prompt tokens ingested so far
	PromptTotal      int     // full prompt size in tokens (0 = unknown)
	PromptCached     int     // prompt tokens reused from provider cache
	PromptPrepared   int     // subset of PromptCached evaluated earlier in this same call
	CompletionTokens int     // visible + reasoning completion tokens generated
	TokensPerSecond  float64 // Registry live: recent phase rate; Final: provider average (0 = unknown/idle)
	Final            bool    // authoritative end-of-call counters
}

// ProgressPhaseCompacting marks provider-side context compaction. The panel
// shows its existing context-optimization label instead of the thinking one.
const ProgressPhaseCompacting = "compacting"

// ProgressPhaseQueued marks a built-in engine call waiting for another
// generation to release the engine's single native slot. The panel shows a
// waiting label and no throughput; Stop cancels the wait.
const ProgressPhaseQueued = "queued"

// progressReporter is the optional ChatProvider side-channel for
// GenerationProgress. Registry installs the sink before Stream when the
// provider supports it; the sink may be called from another goroutine.
type progressReporter interface {
	setProgressSink(func(GenerationProgress))
}

// progressModeReporter refines progressReporter for providers whose counters
// arrive only in the terminal record. They are authoritative totals, but they
// must not be presented as live prefill progress. Providers that omit this
// interface have unknown progress precision.
type progressModeReporter interface {
	progressMode() string // "exact" | "terminal" | "estimated"
}

// reasoningReporter is the optional ChatProvider side-channel for the model's
// hidden thinking TEXT (the visible reply keeps flowing through onDelta; the
// hidden token count keeps flowing as empty deltas). Registry installs the
// sink before Stream when the provider supports it; the panel shows the text
// in a collapsed "Thinking…" spoiler. The sink may be called from another
// goroutine, but never concurrently.
type reasoningReporter interface {
	setReasoningSink(func(string))
}
