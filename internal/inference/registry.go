// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/quardexus/agentkit"
)

// Registry is shared provider infrastructure. It owns reusable transports,
// but conversation identities and context policy belong to the caller.
type Registry struct {
	store          *Store
	deps           RegistryDeps
	effortMetadata effortMetadataCache
	openAIFacts    openAIFactsCache
	cliModels      cliModelCache
	nativeCatalogs nativeCatalogCache
	codexPool      *codexAppPool
	binaries       cliBinaryStamps
	prefetching    atomic.Bool
	prefetchAgain  atomic.Bool
	devices        atomic.Pointer[DeviceModels]
}
type RegistryDeps struct {
	Store           *Store
	WorkDir         string
	ProviderFactory func(providerID, model string) (ChatProvider, error)
	// Optional host seams keep discovery independent from the conversation
	// runner. Defaults use the same installation snapshot as the picker and
	// AgentKit's native, non-generating model discovery.
	CLIAgents       func(context.Context) []CLIAgent
	CLIModelCatalog func(context.Context, agentkit.Installation) (agentkit.ModelCatalog, error)
	CLIModelDetails func(context.Context, agentkit.Installation, string) (agentkit.Model, error)
	// CLICommandContext replaces exec.CommandContext for the CLI agents Resolve
	// builds, so process-level tests drive the production resolution path with
	// a fake CLI. Production leaves it nil.
	CLICommandContext func(context.Context, string, ...string) *exec.Cmd
	// ModelCatalogPath persists slow native model catalogs (Antigravity) across
	// restarts. Empty keeps them in memory only.
	ModelCatalogPath string
}

func NewRegistry(deps RegistryDeps) *Registry {
	if deps.Store == nil {
		deps.Store = NewStore("")
	}
	r := &Registry{store: deps.Store, deps: deps, codexPool: newCodexAppPool()}
	r.cliModels.path = deps.ModelCatalogPath
	return r
}
func (r *Registry) Store() *Store { return r.store }

// Close releases resident provider processes after the host stops its turns.
func (r *Registry) Close() error {
	if r == nil || r.codexPool == nil {
		return nil
	}
	return r.codexPool.Close()
}

// CloseNativeRuntime stops the owned process for an exact native thread without
// deleting its retained conversation. It also covers pauses between host tools.
func (r *Registry) CloseNativeRuntime(id string) error {
	if r == nil || r.codexPool == nil {
		return nil
	}
	return r.codexPool.stop(id)
}

// FinalizeNativeRuntime waits for the retained native history to be flushed at
// the end of a host turn. Terminal model output alone is not an exit receipt.
func (r *Registry) FinalizeNativeRuntime(ctx context.Context, id string) error {
	if r == nil || r.codexPool == nil {
		return nil
	}
	return r.codexPool.finish(ctx, id)
}

func (r *Registry) cliAgents(ctx context.Context) []CLIAgent {
	agents := r.currentCLIAgents
	if r.deps.CLIAgents != nil {
		agents = r.deps.CLIAgents
	}
	var supported []CLIAgent
	for _, agent := range agents(ctx) {
		if supportsLocalCLI(agent.ID) && (agent.Surface == "" || agent.Surface == agentkit.SurfaceCLI) {
			supported = append(supported, agent)
		}
	}
	return supported
}

// Request contains precisely the caller-owned prompt for one model call.
type Request struct {
	Effort string
	// ManagedTools asks a native runner to use the caller's tool workflow.
	// It is independent of sampling; false preserves ordinary provider behavior.
	ManagedTools bool
	// ToolNames are the tools a ManagedTools reply may call. A provider that
	// constrains replies (the local Ollama envelope) restricts a call's name to
	// them; empty leaves any name to the caller's own validation.
	ToolNames []string
	// LockNativeTools demands that the provider's side can act through nothing but
	// ManagedTools. A provider that cannot promise it fails before dispatch.
	LockNativeTools bool
	// CLIIsolation is a host-owned execution policy for internal one-call jobs.
	// Public conversation input never sets it. The non-empty policy must fail
	// closed unless the selected CLI adapter implements that exact policy.
	CLIIsolation CLIIsolationPolicy
	// StructuredOutput is a host-owned exact response contract. Public model
	// input never supplies it, and unsupported providers fail before dispatch.
	StructuredOutput *StructuredOutput
	// PrefixCache is optional host-owned acceleration; only the built-in engine
	// consumes it. It never changes the caller's authoritative full prompt.
	PrefixCache *PrefixCache
	// Native continues the CLI agent's own append-only session for a public
	// conversation. Messages stays the full logical context: it bootstraps a
	// session and reseeds one that cannot continue. Nil keeps one-shot calls.
	Native *NativeSessionRequest
	// Profile is requested sampling; unsupported transports (including CLI) ignore it.
	// Empty preserves the existing ProfileChat behavior.
	Profile  GenerationProfile
	Provider string
	Model    string
	System   string
	Messages []Message
	OnDelta  func(string)
	// OnMode reports exact, terminal, estimated, or empty (unknown) before streaming.
	OnMode      func(string)
	OnProgress  func(GenerationProgress)
	OnReasoning func(string)
	// OnDispatch records each applied host-visible attempt before it is sent.
	// Returning an error prevents that attempt; nil preserves ordinary callers.
	OnDispatch func(Dispatch) error
}

type CLIIsolationPolicy string

const CLIIsolationFreshNoTools CLIIsolationPolicy = "fresh-no-tools"

// AGY exposes no native tools-off switch. This weaker, explicit policy runs AGY
// with --sandbox in a fresh empty working directory, disables slash commands,
// and requires its request-review permission mode, so AGY itself denies any
// action that needs review. Native tool and subagent steps inside that sandbox
// are informational and logged by sanitized name only; the terminal result
// with the exact schema and response envelope decides the turn. It supports
// host-owned completions, including managed agent replies through a private
// response envelope. It is not full tools-off isolation.
const CLIIsolationFreshStructured CLIIsolationPolicy = "fresh-structured-sandbox"

func validCLIIsolation(request Request) bool {
	switch request.CLIIsolation {
	case CLIIsolationFreshNoTools:
		if request.Provider == "cli:claude" || request.Provider == "cli:codex" {
			return true
		}
		if id, ok := strings.CutPrefix(request.Provider, "cli:"); ok {
			return isKnownACPAgent(id)
		}
		return false
	case CLIIsolationFreshStructured:
		return request.Provider == "cli:agy"
	default:
		return false
	}
}

type Result struct {
	ReportedModel string           `json:"reported_model,omitempty"`
	Text          string           `json:"text"`
	FinishReason  string           `json:"finish_reason"`
	Usage         *CompletionUsage `json:"usage,omitempty"`
	Capacity      *CallCapacity    `json:"capacity,omitempty"`
	DurationMS    int64            `json:"duration_ms"`
	// PrefixCache reports whether and how much prompt state the built-in
	// engine reused (live dialog, restored snapshot or none).
	PrefixCache *PrefixCacheTelemetry `json:"prefix_cache,omitempty"`
	// Native reports the native CLI session a Request.Native call ran in,
	// also when the call failed after a launch was attempted.
	Native *NativeSessionResult `json:"native,omitempty"`
	// NativeCall: the provider itself reported the tool call that ends Text.
	NativeCall bool `json:"native_call,omitempty"`
}

// Complete makes one plain call. It does not add prompts, store history or
// repair an answer. An HTTP provider that fails for a moment before its answer
// begins is asked once more; the only deadline is the one the user set for the
// provider. Cancellation belongs to the caller.
func (r *Registry) Complete(ctx context.Context, request Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if strings.HasPrefix(request.Provider, "builtin:") && len(messageAttachments(request.Messages)) != 0 {
		return Result{}, unsupportedAttachments("Bonsai", "the built-in model is text-only")
	}
	if err := validateToolLock(request); err != nil {
		return Result{}, err
	}
	if IsDeviceProvider(request.Provider) {
		return r.completeOnDevice(ctx, request)
	}
	if request.Native != nil {
		if err := validateNativeSession(request); err != nil {
			return Result{}, err
		}
	}
	if request.PrefixCache != nil {
		if err := validatePrefixCache(*request.PrefixCache, request.System); err != nil {
			return Result{}, err
		}
		ctx = withPrefixCache(ctx, request.PrefixCache)
	}
	if request.CLIIsolation != "" {
		if !validCLIIsolation(request) {
			return Result{}, fmt.Errorf("CLI isolation policy %q is unsupported for provider %q", request.CLIIsolation, request.Provider)
		}
	}
	if request.StructuredOutput != nil {
		if err := validateStructuredOutput(*request.StructuredOutput); err != nil {
			return Result{}, err
		}
		kind, _, ok := strings.Cut(request.Provider, ":")
		if !ok || kind == "cli" && !validCLIIsolation(request) {
			return Result{}, fmt.Errorf("structured output is unsupported for provider %q", request.Provider)
		}
	}
	provider, err := r.Resolve(ctx, request.Provider, request.Model)
	if err != nil {
		return Result{}, err
	}
	if err := validateProviderAttachments(ctx, request.Provider, provider, messageAttachments(request.Messages)); err != nil {
		return Result{}, err
	}
	if err := r.configureEffort(ctx, provider, request.Effort); err != nil {
		return Result{}, err
	}
	if request.StructuredOutput != nil && strings.HasPrefix(request.Provider, "builtin:") {
		// A disconnected hosted engine must not route private memory evidence
		// through the legacy localhost OpenAI bridge (which may belong to an
		// unrelated server). Only the qualified hosted transport owns this ID.
		if _, ok := provider.(*hostedChatProvider); !ok {
			return Result{}, fmt.Errorf("built-in structured output requires the running hosted engine")
		}
	}
	var isolatedCLI *cliProvider
	if request.CLIIsolation != "" {
		var ok bool
		isolatedCLI, ok = provider.(*cliProvider)
		if !ok || request.Provider != "cli:"+isolatedCLI.kind {
			return Result{}, fmt.Errorf("provider %q does not implement the required CLI isolation policy", request.Provider)
		}
	}
	var nativeCLI *cliProvider
	if request.Native != nil {
		if cli, ok := provider.(*cliProvider); ok && request.Provider == "cli:"+cli.kind {
			nativeCLI = cli
		} else {
			return Result{}, fmt.Errorf("provider %q does not implement native CLI sessions", request.Provider)
		}
	}
	var structured structuredCompletionChatProvider
	if request.StructuredOutput != nil && isolatedCLI == nil {
		var ok bool
		structured, ok = provider.(structuredCompletionChatProvider)
		if !ok {
			return Result{}, fmt.Errorf("provider %q does not implement structured output", request.Provider)
		}
		if err := structured.ValidateStructuredOutput(ctx, *request.StructuredOutput); err != nil {
			return Result{}, err
		}
	}
	var capacitySource capacityReporter
	if source, ok := provider.(capacityReporter); ok {
		capacitySource = source
		capacitySource.resetCallCapacity()
	}
	mode := ""
	if reporter, ok := provider.(progressModeReporter); ok {
		switch reported := reporter.progressMode(); reported {
		case "exact", "terminal", "estimated":
			mode = reported
		}
	}
	progressSink := request.OnProgress
	dispatchSink := request.OnDispatch
	if _, ok := provider.(progressReporter); ok && progressSink != nil && mode != "" {
		progress := newRecentProgress(ctx, progressSink)
		defer progress.close()
		progressSink = progress.observe
		dispatchSink = func(dispatch Dispatch) error {
			progress.reset()
			if request.OnDispatch != nil {
				return request.OnDispatch(dispatch)
			}
			return nil
		}
	}
	if p, ok := provider.(dispatchReporter); ok {
		p.setDispatchSink(dispatchSink)
		defer p.setDispatchSink(nil)
	} else if err := recordDispatch(ctx, request.OnDispatch, "opaque", map[string]string{
		"reason": "provider does not expose applied input", "scope": "caller input only",
	}); err != nil {
		return Result{}, err
	}
	if request.OnMode != nil {
		request.OnMode(mode)
	}
	if p, ok := provider.(progressReporter); ok {
		p.setProgressSink(progressSink)
		defer p.setProgressSink(nil)
	}
	if p, ok := provider.(reasoningReporter); ok {
		p.setReasoningSink(request.OnReasoning)
		defer p.setReasoningSink(nil)
	}
	if request.OnDelta == nil {
		request.OnDelta = func(string) {}
	}
	var reasoning *reasoningFilter
	if !strings.HasPrefix(request.Provider, "cli:") {
		visible := request.OnDelta
		reasoning = newReasoningFilter(visible, func(text string) {
			if request.OnReasoning != nil {
				request.OnReasoning(text)
			}
			visible("")
		})
		request.OnDelta = reasoning.push
	}
	profile := request.Profile
	if profile == "" {
		profile = ProfileChat
	}
	started := time.Now()
	callCtx, endLimit := withCallLimit(ctx, provider)
	defer endLimit()
	var completion CompletionResult
	var native *NativeSessionResult
	if structured != nil {
		completion, err = retryBeforeAnswer(callCtx, progressSink, request.OnDelta, func(onDelta func(string)) (CompletionResult, error) {
			return structured.StreamStructuredCompletionProfile(callCtx, request.System, request.Messages, profile, *request.StructuredOutput, onDelta)
		})
	} else if isolatedCLI != nil {
		completion.Text, err = isolatedCLI.stream(ctx, request.System, request.Messages, request.OnDelta, cliStreamPolicy{
			managedTools: request.ManagedTools,
			lockTools:    request.LockNativeTools,
			isolation:    request.CLIIsolation,
			structured:   request.StructuredOutput,
		})
	} else if nativeCLI != nil {
		session := *request.Native
		session.lockTools = request.LockNativeTools
		completion, native, err = nativeCLI.streamNative(ctx, request.System, request.Messages, request.OnDelta, session, request.ManagedTools)
	} else if cli, ok := provider.(*cliProvider); ok && request.ManagedTools && (cli.kind == "codex" || cli.kind == "claude" || cli.kind == "agy" || cli.protocol == agentkit.ProtocolACP) {
		completion.Text, err = cli.stream(ctx, request.System, request.Messages, request.OnDelta, cliStreamPolicy{managedTools: true, lockTools: request.LockNativeTools})
	} else {
		if request.ManagedTools {
			// The agent's tool protocol parses this reply (ollama_envelope.go).
			callCtx = withToolProtocolReplies(callCtx, request.ToolNames)
		}
		completion, err = retryBeforeAnswer(callCtx, progressSink, request.OnDelta, func(onDelta func(string)) (CompletionResult, error) {
			return streamProviderCompletion(callCtx, provider, request.System, request.Messages, profile, onDelta)
		})
	}
	if err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		err = &callLimitError{provider: provider.Label(), limit: callLimit(provider)}
	}
	if reasoning != nil {
		streamComplete := reasoning.finish()
		visible, thought, marked, complete := splitReasoningText(completion.Text)
		// Some transports return only terminal text. Do not duplicate thoughts
		// already delivered by streaming or by a native reasoning field.
		if marked && !reasoning.streamed && request.OnReasoning != nil {
			request.OnReasoning(thought)
		}
		if answer, thought, found := splitClosedThought(visible); found && !marked {
			visible = answer
			if request.OnReasoning != nil {
				request.OnReasoning(thought)
			}
		}
		completion.Text = visible
		if (!complete || !streamComplete) && err == nil {
			err = incompleteProviderStream("provider ended inside an unclosed reasoning block")
		}
	}
	var capacity *CallCapacity
	if capacitySource != nil {
		capacity = capacitySource.callCapacity()
	}
	return Result{Text: completion.Text, ReportedModel: completion.ReportedModel, FinishReason: completion.FinishReason, Usage: completion.Usage, Capacity: capacity,
		DurationMS: time.Since(started).Milliseconds(), PrefixCache: completion.PrefixCache, Native: native, NativeCall: completion.NativeCall}, err
}

type outputLimitKey struct{}

// WithOutputLimit caps the tokens an API provider resolved under ctx may
// generate; the smaller of it and the provider's configured max_tokens applies.
func WithOutputLimit(ctx context.Context, tokens int) context.Context {
	if tokens <= 0 {
		return ctx
	}
	return context.WithValue(ctx, outputLimitKey{}, tokens)
}

func capOutputTokens(ctx context.Context, cfg *ProviderConfig) {
	if limit, _ := ctx.Value(outputLimitKey{}).(int); limit > 0 && (cfg.MaxTokens <= 0 || cfg.MaxTokens > limit) {
		cfg.MaxTokens = limit
	}
}

func (s *Registry) openAIProvider(cfg ProviderConfig) *openAIProvider {
	provider := newOpenAIProvider(cfg)
	provider.facts = s.openAIFacts.of(cfg)
	return provider
}

func (s *Registry) Resolve(ctx context.Context, providerID, model string) (ChatProvider, error) {
	if s.deps.ProviderFactory != nil {
		return s.deps.ProviderFactory(providerID, model)
	}
	kind, id, ok := strings.Cut(providerID, ":")
	if !ok {
		return nil, fmt.Errorf("invalid provider id %q", providerID)
	}
	switch kind {
	case "device":
		if _, err := s.deviceModels(); err != nil {
			return nil, err
		}
		return &deviceProvider{registry: s, id: providerID, model: model}, nil

	case "api":
		cfg, found := s.store.Get(id)
		if !found {
			return nil, fmt.Errorf("provider %q not configured", id)
		}
		capOutputTokens(ctx, &cfg)
		if model != "" {
			cfg.Model = model
		}
		if cfg.Model == "" {
			return nil, fmt.Errorf("no model selected for %s", cfg.Name)
		}
		if cfg.Type == "anthropic" {
			return newAnthropicProvider(cfg), nil
		}
		if cfg.Type == "ollama" {
			return newOllamaProvider(cfg), nil
		}
		return s.openAIProvider(cfg), nil

	case "local":
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		def, found := localServerByID(id)
		if !found {
			return nil, fmt.Errorf("unknown local server %q", id)
		}
		cfg := ProviderConfig{ID: providerID, Type: def.Type, Name: def.Name, BaseURL: def.BaseURL, Model: model}
		if cfg.Model == "" {
			// Pick the first chat-capable model the server offers (Ollama also
			// lists embedding and reranker models). A local runtime may still be
			// loading when it is first asked for its list.
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			var models []string
			var err error
			if def.Type == "ollama" {
				models, err = listOllamaModels(ctx, def.BaseURL, "")
			} else {
				models, err = listOpenAIModels(ctx, def.BaseURL, "")
			}
			if err != nil || len(models) == 0 {
				return nil, fmt.Errorf("%s: no models available (%v)", def.Name, err)
			}
			cfg.Model = pickChatModel(models)
			if cfg.Model == "" {
				return nil, fmt.Errorf("%s: no chat-capable model found — select one explicitly", def.Name)
			}
		}
		if def.Type == "ollama" {
			return newOllamaProvider(cfg), nil
		}
		return s.openAIProvider(cfg), nil

	case "builtin":
		// Built-in models run only in the engine page Multidex starts and
		// owns (builtinhost.go). The picker id carries the weight build
		// ("builtin:q1"/"builtin:v25_pq2"/"builtin:v25_ptq1"); the legacy
		// "builtin:bonsai" id resolves to the first variant and Bonsai 2's
		// "builtin:v2_pq2" to its replacement, Bonsai 2.5 PQ2. Another retired
		// or unknown build such as "builtin:q2" is refused rather than served
		// by another model. Without a connected engine page the call is refused
		// as unavailable and never falls back to another endpoint.
		host := GetBuiltinHost()
		if host == nil {
			return nil, newBuiltinUnavailable(nil, providerID, BuiltinUnavailableNoEngine, nil)
		}
		resolved, ok := host.ResolveRequestedVariantID(id)
		if !ok {
			return nil, fmt.Errorf("built-in model %q is not available", providerID)
		}
		if !host.PageConnected() {
			return nil, newBuiltinUnavailable(host, providerID, BuiltinUnavailableNotConnected, errHostedPageNotConnected)
		}
		return newHostedVariantChatProvider(host, resolved), nil

	case "cli":
		// The picker offered this agent from the same snapshot — no need to
		// scan anything to resolve it.
		for _, a := range s.cliAgents(ctx) {
			if a.ID != id {
				continue
			}
			if !a.Supported {
				return nil, fmt.Errorf("%s: %s", a.Name, a.Note)
			}
			if a.Detected {
				provider := newCLIProvider(a, s.deps.WorkDir)
				provider.commandContext = s.deps.CLICommandContext
				provider.codexPool = s.codexPool
				if id == "agy" {
					provider.recheckVersion = func(ctx context.Context) string { return s.recheckCLIVersion(ctx, a) }
				}
				if id == "codex" || id == "claude" || id == "agy" || id == "cursor" || a.Protocol == agentkit.ProtocolACP {
					provider.model = strings.TrimSpace(model)
				}
				return provider, nil
			}
			break
		}
		return nil, fmt.Errorf("CLI agent %q is not installed", id)
	}
	return nil, fmt.Errorf("invalid provider id %q", providerID)
}

// ListModels lists the models a picker entry can use.
func (s *Registry) ListModels(ctx context.Context, providerID string) ([]string, error) {
	kind, id, ok := strings.Cut(providerID, ":")
	if !ok {
		return nil, fmt.Errorf("invalid provider id %q", providerID)
	}
	switch kind {
	case "device":
		catalog, err := s.deviceCatalog(ctx, providerID, "")
		return catalog.Models, err
	case "api":
		cfg, found := s.store.Get(id)
		if !found {
			return nil, fmt.Errorf("provider %q not configured", id)
		}
		if cfg.Type == "anthropic" {
			return listAnthropicModels(ctx, cfg.BaseURL, cfg.APIKey, cfg.ExtraHeaders)
		}
		if cfg.Type == "ollama" {
			return listOllamaModels(ctx, cfg.BaseURL, cfg.APIKey, cfg.ExtraHeaders)
		}
		return listOpenAIModels(ctx, cfg.BaseURL, cfg.APIKey, cfg.ExtraHeaders)
	case "local":
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		def, found := localServerByID(id)
		if !found {
			return nil, fmt.Errorf("unknown local server %q", id)
		}
		if def.Type == "ollama" {
			return listOllamaModels(ctx, def.BaseURL, "")
		}
		return listOpenAIModels(ctx, def.BaseURL, "")
	case "cli":
		catalog, _, err := s.listCLIModelCatalog(ctx, id, false)
		if err != nil {
			return nil, err
		}
		return cliModelNames(catalog), nil
	}
	return nil, fmt.Errorf("models are not listable for %q", providerID)
}

func cliModelNames(catalog agentkit.ModelCatalog) []string {
	models := make([]string, 0, len(catalog.Models))
	for _, model := range catalog.Models {
		models = append(models, model.ID)
	}
	return models
}

// ProbeModels lists models from an unsaved provider form. When cfg.ID names an
// existing provider, omitted secret fields inherit the stored values so the UI
// never needs to read a saved API key back from the server; another address
// inherits none.
func (s *Registry) ProbeModels(ctx context.Context, cfg ProviderConfig) ([]string, error) {
	if cfg.ID != "" {
		stored, ok := s.store.Get(cfg.ID)
		if !ok {
			return nil, fmt.Errorf("provider %q not found", cfg.ID)
		}
		if cfg.Type == "" {
			cfg.Type = stored.Type
		}
		if cfg.BaseURL == "" && cfg.Type != "anthropic" {
			cfg.BaseURL = stored.BaseURL
		}
		cfg.keepSecretsOf(stored)
	}
	if err := refuseAddressSecrets(cfg.BaseURL); err != nil {
		return nil, err
	}
	cfg.Type = strings.ToLower(strings.TrimSpace(cfg.Type))
	switch cfg.Type {
	case "anthropic":
		return listAnthropicModels(ctx, strings.TrimSpace(cfg.BaseURL), cfg.APIKey, cfg.ExtraHeaders)
	case "openai":
		if strings.TrimSpace(cfg.BaseURL) == "" {
			return nil, fmt.Errorf("base_url is required for OpenAI-compatible providers")
		}
		return listOpenAIModels(ctx, strings.TrimSpace(cfg.BaseURL), cfg.APIKey, cfg.ExtraHeaders)
	case "ollama":
		if strings.TrimSpace(cfg.BaseURL) == "" {
			return nil, fmt.Errorf("base_url is required for native Ollama providers")
		}
		return listOllamaModels(ctx, strings.TrimSpace(cfg.BaseURL), cfg.APIKey, cfg.ExtraHeaders)
	default:
		return nil, fmt.Errorf("unknown provider type %q", cfg.Type)
	}
}

func mergeConsecutiveRoles(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if n := len(out); n > 0 && out[n-1].Role == m.Role {
			out[n-1].Content += "\n\n" + m.Content
			out[n-1].Attachments = append(out[n-1].Attachments, m.Attachments...)
			continue
		}
		m.Attachments = append([]Attachment(nil), m.Attachments...)
		out = append(out, m)
	}
	return out
}

// PickChatModel returns the first model that can hold a conversation.
func PickChatModel(models []string) string { return pickChatModel(models) }

func pickChatModel(models []string) string {
	for _, m := range models {
		l := strings.ToLower(m)
		if strings.Contains(l, "embed") || strings.Contains(l, "bge") || strings.Contains(l, "rerank") {
			continue
		}
		return m
	}
	return ""
}
