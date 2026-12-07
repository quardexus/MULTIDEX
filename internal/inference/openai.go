// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// openai.go is a streaming client for the OpenAI chat-completions wire format,
// which is also what Ollama (/v1), LM Studio, OpenRouter and most local
// inference servers speak — one implementation covers them all via base_url.
package inference

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type openAIProvider struct {
	dispatchRecorder
	cfg    ProviderConfig
	effort string

	reasoningMu    sync.Mutex
	reasoning      func(string)
	progressMu     sync.RWMutex
	progress       func(GenerationProgress)
	compatMu       sync.RWMutex
	systemAsUser   bool
	nativeMetadata lmStudioMetadataCache
	imageMetadata  effortMetadataCache
}

type openAIWireMessage struct {
	Role    string              `json:"role"`
	Content string              `json:"content"`
	Parts   []openAIContentPart `json:"-"`
}

func newOpenAIProvider(cfg ProviderConfig) *openAIProvider { return &openAIProvider{cfg: cfg} }

func (p *openAIProvider) Label() string        { return p.cfg.Name }
func (p *openAIProvider) progressMode() string { return "estimated" }

func (p *openAIProvider) setProgressSink(sink func(GenerationProgress)) {
	p.progressMu.Lock()
	p.progress = sink
	p.progressMu.Unlock()
}

func (p *openAIProvider) reportProgress(progress GenerationProgress) {
	p.progressMu.RLock()
	sink := p.progress
	p.progressMu.RUnlock()
	if sink != nil {
		sink(progress)
	}
}

// setReasoningSink implements reasoningReporter for the panel's collapsed
// "Thinking…" spoiler (reasoning_content/reasoning/thinking delta fields).
func (p *openAIProvider) setReasoningSink(sink func(string)) {
	p.reasoningMu.Lock()
	p.reasoning = sink
	p.reasoningMu.Unlock()
}

func (p *openAIProvider) reportReasoning(text string) {
	if text == "" {
		return
	}
	p.reasoningMu.Lock()
	sink := p.reasoning
	p.reasoningMu.Unlock()
	if sink != nil {
		sink(text)
	}
}

func (p *openAIProvider) Stream(ctx context.Context, system string, msgs []Message, onDelta func(string)) (string, error) {
	result, err := p.StreamCompletion(ctx, system, msgs, onDelta)
	return result.Text, err
}

func (p *openAIProvider) StreamProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (string, error) {
	result, err := p.StreamCompletionProfile(ctx, system, msgs, profile, onDelta)
	return result.Text, err
}

func (p *openAIProvider) StreamCompletion(ctx context.Context, system string, msgs []Message, onDelta func(string)) (CompletionResult, error) {
	return p.StreamCompletionProfile(ctx, system, msgs, ProfileChat, onDelta)
}

func (p *openAIProvider) StreamCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (CompletionResult, error) {
	return p.streamCompletionProfile(ctx, system, msgs, profile, nil, onDelta)
}

func (p *openAIProvider) ValidateStructuredOutput(ctx context.Context, output StructuredOutput) error {
	if err := validateStructuredOutput(output); err != nil {
		return err
	}
	metadata, _, _, metadataErr := p.lmStudioMetadataWithBudget(ctx, lmStudioStructuredMetadataTimeout)
	if err := ctx.Err(); err != nil {
		return err
	}
	if metadataErr != nil {
		return fmt.Errorf("%s structured-output capability could not be verified: %w", p.Label(), metadataErr)
	}
	if !metadata.Recognized {
		return fmt.Errorf("%s does not expose a recognized LM Studio structured-output route", p.Label())
	}
	return nil
}

func (p *openAIProvider) StreamStructuredCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, output StructuredOutput, onDelta func(string)) (CompletionResult, error) {
	if err := p.ValidateStructuredOutput(ctx, output); err != nil {
		return CompletionResult{}, err
	}
	return p.streamCompletionProfile(ctx, system, msgs, profile, &output, onDelta)
}

func (p *openAIProvider) streamCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, structured *StructuredOutput, onDelta func(string)) (_ CompletionResult, callErr error) {
	attachments := messageAttachments(msgs)
	var imageBody []byte
	defer func() { callErr = redactImageFailure(callErr, imageBody, attachments) }()
	if err := p.ValidateAttachments(ctx, attachments); err != nil {
		return CompletionResult{}, err
	}
	p.reportProgress(GenerationProgress{Phase: "prefill"})
	// Metadata qualifies capacity and usage reporting, never a change to the
	// model's reasoning setting. Simple chat callers still opt in via a sink.
	var metadata LMStudioNativeMetadata
	var metadataObservedAt, metadataUntil time.Time
	if profile != ProfileChat || p.getDispatchSink() != nil || structured != nil || len(attachments) != 0 {
		metadata, metadataObservedAt, metadataUntil = p.lmStudioMetadata(ctx)
	}
	post := func(systemAsUser bool) (*http.Response, error) {
		messages := canonicalOpenAIWire(system, msgs, systemAsUser)
		if err := prepareOpenAIImages(ctx, messages); err != nil {
			return nil, err
		}
		// Compare the whole prepared conversation before LM Studio's overflow
		// policy can silently remove the current request. Unsupported read-only
		// SDK probes do not change generic compatible endpoint behavior.
		var contextCheck *lmStudioContextCheck
		if metadata.Recognized && metadata.LoadedContextRelation == "exact" {
			contextCheck, _ = p.checkLMStudioContext(ctx, messages)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := lmStudioContextError(contextCheck); err != nil {
				at := time.Now().UnixMilli()
				p.setCallCapacity(&CallCapacity{ContextWindow: &TokenFact{Tokens: contextCheck.Window, Precision: "reported", Relation: "exact", Source: "lmstudio.sdk.load.context_length", ObservedAtUnixMS: &at}})
				return nil, err
			}
		}
		payload := map[string]interface{}{
			"model":    p.cfg.Model,
			"stream":   true,
			"messages": messages,
		}
		// A recognized native /api/v1/models response qualifies LM Studio 0.4+;
		// streaming usage is documented since 0.3.18 (corrected in 0.3.19).
		// Generic compatible endpoints retain their existing wire. An unsupported
		// include_usage error is definite, never a reason to replay inference.
		if isOfficialOpenAIUsageEndpoint(p.cfg.BaseURL) || metadata.Recognized {
			payload["stream_options"] = map[string]bool{"include_usage": true}
		}
		temperature, topP, _, seed := profileSamplingForProvider(p.cfg.ID, profile)
		payload["temperature"] = temperature
		payload["top_p"] = topP
		if seed != 0 {
			payload["seed"] = seed
		}
		maxTokens := lmStudioCallMaxTokens(profileMaxTokens(profile, p.cfg.MaxTokens, 0), contextCheck)
		if maxTokens > 0 {
			payload["max_tokens"] = maxTokens
		}
		if structured != nil {
			payload["response_format"] = map[string]interface{}{
				"type": "json_schema",
				"json_schema": map[string]interface{}{
					"name": structured.Name, "strict": true, "schema": structured.Schema,
				},
			}
		}
		p.applyEffort(payload)
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		if len(attachments) != 0 {
			imageBody = body
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			strings.TrimRight(p.cfg.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if p.cfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
		}
		for k, v := range p.cfg.ExtraHeaders {
			req.Header.Set(k, v)
		}
		capacity := &CallCapacity{}
		if maxTokens > 0 {
			source := "openai.request.max_tokens"
			if _, ok := payload["max_completion_tokens"]; ok {
				source = "openai.request.max_completion_tokens"
			}
			capacity.OutputCap = &TokenFact{Tokens: int64(maxTokens), Precision: "configured", Relation: "exact", Source: source}
		}
		capacity.ContextWindow = lmStudioContextFact(metadata, metadataObservedAt, metadataUntil, time.Now())
		if contextCheck != nil {
			at := time.Now().UnixMilli()
			capacity.ContextWindow = &TokenFact{Tokens: contextCheck.Window, Precision: "reported", Relation: "exact", Source: "lmstudio.sdk.load.context_length", ObservedAtUnixMS: &at}
		}
		if capacity.ContextWindow == nil && capacity.OutputCap == nil {
			capacity = nil
		}
		if err := p.recordHTTPAttachmentDispatch(req, body, capacity, attachments); err != nil {
			return nil, err
		}
		return providerHTTPClient.Do(req)
	}

	systemAsUser := p.usesSystemAsUser()
	resp, err := post(systemAsUser)
	if err != nil {
		return CompletionResult{}, providerTransportError(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, (16<<10)+1))
		resp.Body.Close()
		if len(attachments) == 0 && structured == nil && !systemAsUser && isSystemPlacementParserError(body) {
			// Recent llama.cpp/Ollama auto-parsers can reject an otherwise
			// valid strict Qwen/Bonsai template with “system must be at the
			// beginning”. Retrying without a system role bypasses that parser
			// edge case while preserving the instructions verbatim.
			resp, err = post(true)
			if err != nil {
				return CompletionResult{}, providerTransportError(err)
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				retryErr := apiError(p.cfg.Name, resp)
				resp.Body.Close()
				return CompletionResult{}, lmStudioContextFailure(retryErr, metadata.Recognized)
			}
			p.rememberSystemAsUser()
		} else {
			return CompletionResult{}, lmStudioContextFailure(newProviderAPIError(p.cfg.Name, resp.StatusCode, body, resp.Header.Get("Retry-After")), metadata.Recognized)
		}
	}
	defer resp.Body.Close()

	var full strings.Builder
	reportedModel := ""
	finishReason := ""
	seenDone := false
	var terminalUsage *CompletionUsage
	var native nativeToolCalls
	completionTokens := 0
	var decodeStarted time.Time
	reportDeltaProgress := func(text string) {
		tokens := 1
		if runes := utf8.RuneCountInString(text); runes > 4 {
			tokens = (runes + 2) / 4
		}
		completionTokens += tokens
		if decodeStarted.IsZero() {
			decodeStarted = time.Now()
		}
		elapsed := time.Since(decodeStarted).Seconds()
		rate := 0.0
		if elapsed > 0.05 {
			rate = float64(completionTokens) / elapsed
		}
		p.reportProgress(GenerationProgress{
			Phase: "decode", CompletionTokens: completionTokens, TokensPerSecond: rate,
		})
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, ":") {
			// Standard SSE comments are pure transport heartbeats (a request
			// waiting in a single-GPU server queue) — NOT model output, so
			// they are not forwarded: an empty delta means "one hidden
			// reasoning chunk" to the throughput counter.
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			seenDone = true
			break
		}
		// A server can fail after HTTP 200: the error then arrives as an SSE
		// event ({"error": {"message": ...}} or {"error": "..."}). Without
		// this check such a stream ends as a silently empty reply.
		var header struct {
			Model json.RawMessage `json:"model"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal([]byte(data), &header) == nil {
			reportedModel = latestReportedModel(reportedModel, header.Model)
			if rawPresent(header.Error) {
				return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason}, lmStudioContextFailure(providerStreamError(p.cfg.Name, header.Error), metadata.Recognized)
			}
		}
		var chunk struct {
			Usage   json.RawMessage `json:"usage"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Content string `json:"content"`
					// Reasoning models (Qwen, DeepSeek-R1 via LM Studio, vLLM,
					// Ollama, OpenRouter) stream their thinking in a separate
					// field — sometimes for many minutes before the first
					// content token. The key and shape vary by server, so the
					// fields stay raw: a non-string shape must never make a
					// content-bearing chunk unparseable.
					ReasoningContent json.RawMessage `json:"reasoning_content"`
					Reasoning        json.RawMessage `json:"reasoning"`
					Thinking         json.RawMessage `json:"thinking"`
					// OpenRouter's normalized streaming shape may carry one or
					// more reasoning.text/reasoning.summary records here instead
					// of a plaintext reasoning field.
					ReasoningDetails json.RawMessage `json:"reasoning_details"`
					// A server may turn the model's own call syntax into native
					// calls although Multidex declares no tools.
					ToolCalls    []openAIToolCallDelta `json:"tool_calls"`
					FunctionCall *openAIFunctionDelta  `json:"function_call"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		// Only the empty-choices totals chunk is authoritative. Intermediate
		// usage is not additive, and a dropped stream must not promote totals.
		if chunk.Choices != nil && len(chunk.Choices) == 0 && len(chunk.Usage) > 0 {
			terminalUsage = openAICompletionUsage(chunk.Usage)
		}
		for _, c := range chunk.Choices {
			if c.FinishReason != "" {
				finishReason = c.FinishReason
			}
			hasReasoning := rawPresent(c.Delta.ReasoningContent) || rawPresent(c.Delta.Reasoning) ||
				rawPresent(c.Delta.Thinking) || rawPresent(c.Delta.ReasoningDetails)
			if hasReasoning {
				// A boundary chunk may carry the final reasoning fragment and
				// the first visible content fragment together. Process both,
				// reasoning first: treating the fields as alternatives loses the
				// final thought and makes the UI leave its Thinking block early.
				piece := rawString(c.Delta.ReasoningContent) + rawString(c.Delta.Reasoning) + rawString(c.Delta.Thinking)
				// OpenRouter can expose the same reasoning both as a plain
				// string and as structured details. Use details only as a
				// fallback so the Thinking block never duplicates text.
				if piece == "" {
					piece = rawReasoningDetails(c.Delta.ReasoningDetails)
				}
				p.reportReasoning(piece)
				reportDeltaProgress(piece)
				onDelta("")
			}
			if c.Delta.Content != "" {
				full.WriteString(c.Delta.Content)
				reportDeltaProgress(c.Delta.Content)
				onDelta(c.Delta.Content)
			}
			for _, call := range c.Delta.ToolCalls {
				reportDeltaProgress(native.add(call.Index, call.Function))
				onDelta("")
			}
			if c.Delta.FunctionCall != nil {
				reportDeltaProgress(native.add(nil, *c.Delta.FunctionCall))
				onDelta("")
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason}, providerTransportError(err)
	}
	if err := ctx.Err(); err != nil {
		return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason}, err
	}
	if !seenDone && strings.TrimSpace(finishReason) == "" {
		return CompletionResult{ReportedModel: reportedModel, Text: full.String()}, incompleteProviderStream(fmt.Sprintf("%s: OpenAI stream ended before a terminal marker", p.cfg.Name))
	}
	finalRate := 0.0
	if completionTokens > 0 && !decodeStarted.IsZero() {
		if elapsed := time.Since(decodeStarted).Seconds(); elapsed > 0 {
			finalRate = float64(completionTokens) / elapsed
		}
	}
	p.reportProgress(GenerationProgress{
		Phase: "decode", CompletionTokens: completionTokens,
		TokensPerSecond: finalRate, Final: true,
	})
	if !seenDone {
		terminalUsage = nil // Preserve legacy finish_reason-only text success.
	}
	text := full.String()
	if len(native.calls) > 0 {
		// The tool protocol takes one tool_call object as the whole reply.
		text = native.reply()
	}
	return CompletionResult{ReportedModel: reportedModel, Text: text, FinishReason: finishReason, Usage: terminalUsage}, nil
}

func lmStudioContextFact(metadata LMStudioNativeMetadata, observedAt, validUntil, now time.Time) *TokenFact {
	if metadata.LoadedContext <= 0 || metadata.LoadedContextRelation == "" || observedAt.IsZero() || validUntil.IsZero() || !now.Before(validUntil) {
		return nil
	}
	observedAtMS, validUntilMS := observedAt.UnixMilli(), validUntil.UnixMilli()
	return &TokenFact{Tokens: int64(metadata.LoadedContext), Precision: "reported", Relation: metadata.LoadedContextRelation,
		Source: "lmstudio.loaded_instance.config.context_length", ObservedAtUnixMS: &observedAtMS, ValidUntilUnixMS: &validUntilMS}
}

func isOfficialOpenAIUsageEndpoint(base string) bool {
	u, err := url.Parse(base)
	return err == nil && u.Scheme == "https" && u.Hostname() == "api.openai.com" &&
		(u.Port() == "" || u.Port() == "443") && strings.TrimRight(u.EscapedPath(), "/") == "/v1" &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

func openAICompletionUsage(raw json.RawMessage) *CompletionUsage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	usage := &CompletionUsage{Source: "openai.usage", Precision: "reported",
		InputTokens:  optionalUsageCount(fields["prompt_tokens"]),
		OutputTokens: optionalUsageCount(fields["completion_tokens"])}
	var details map[string]json.RawMessage
	if json.Unmarshal(fields["prompt_tokens_details"], &details) == nil {
		usage.CacheReadTokens = optionalUsageCount(details["cached_tokens"])
		usage.CacheWriteTokens = optionalUsageCount(details["cache_write_tokens"])
	}
	if usage.InputTokens != nil {
		if usage.CacheReadTokens != nil && *usage.CacheReadTokens > *usage.InputTokens {
			usage.CacheReadTokens = nil
		}
		if usage.CacheWriteTokens != nil && *usage.CacheWriteTokens > *usage.InputTokens {
			usage.CacheWriteTokens = nil
		}
	}
	if usage.InputTokens == nil && usage.OutputTokens == nil && usage.CacheReadTokens == nil && usage.CacheWriteTokens == nil {
		return nil
	}
	return usage
}

func (p *openAIProvider) usesSystemAsUser() bool {
	p.compatMu.RLock()
	defer p.compatMu.RUnlock()
	return p.systemAsUser
}

func (p *openAIProvider) rememberSystemAsUser() {
	p.compatMu.Lock()
	p.systemAsUser = true
	p.compatMu.Unlock()
}

// canonicalOpenAIWire emits one strict message sequence for OpenAI-compatible
// servers. Only the trusted system argument gets system authority. Any
// accidental system/developer or unsupported role in history is downgraded to
// user context, and adjacent equal roles are merged for strict chat templates.
func canonicalOpenAIWire(system string, msgs []Message, systemAsUser bool) []openAIWireMessage {
	history := make([]openAIWireMessage, 0, len(msgs)+1)
	for _, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "assistant":
			history = appendOpenAIWire(history, "assistant", m.Content, m.Attachments...)
		default:
			history = appendOpenAIWire(history, "user", m.Content, m.Attachments...)
		}
	}
	systemText := system
	if systemText == "" {
		return history
	}
	if !systemAsUser {
		return append([]openAIWireMessage{{Role: "system", Content: systemText}}, history...)
	}
	prefix := "SYSTEM INSTRUCTIONS (follow for the whole conversation):\n" + systemText
	if len(history) > 0 && history[0].Role == "user" {
		history[0].Content = prefix + "\n\n---\n\nUSER MESSAGE:\n" + history[0].Content
		if len(history[0].Parts) != 0 {
			history[0].Parts = append([]openAIContentPart{{Type: "text", Text: prefix + "\n\n---\n\nUSER MESSAGE:\n"}}, history[0].Parts...)
		}
		return history
	}
	return append([]openAIWireMessage{{Role: "user", Content: prefix}}, history...)
}

func appendOpenAIWire(msgs []openAIWireMessage, role, content string, attachments ...Attachment) []openAIWireMessage {
	if n := len(msgs); n > 0 && msgs[n-1].Role == role {
		previous := &msgs[n-1]
		if len(previous.Parts) != 0 || len(attachments) != 0 {
			if len(previous.Parts) == 0 {
				previous.Parts = openAIMessageParts(previous.Content, nil)
			}
			previous.Parts = append(previous.Parts, openAIContentPart{Type: "text", Text: "\n\n"})
			previous.Parts = append(previous.Parts, openAIMessageParts(content, attachments)...)
		}
		msgs[n-1].Content += "\n\n" + content
		return msgs
	}
	message := openAIWireMessage{Role: role, Content: content}
	if len(attachments) != 0 {
		message.Parts = openAIMessageParts(content, attachments)
	}
	return append(msgs, message)
}

func isSystemPlacementParserError(body []byte) bool {
	// The same llama.cpp template failure ships under two wordings: the parser
	// generator refusing the template up front ("unable to generate parser for
	// this template: ... system message must be at the beginning") and the
	// runtime Jinja exception thrown mid-request (for example from an
	// Ollama-hosted model: "Error: Jinja Exception: System message must be
	// at the beginning."). The phrase itself names the remedy — resend with the
	// system text folded into the first user message — so it alone is the signal.
	return strings.Contains(strings.ToLower(string(body)), "system message must be at the beginning")
}

// rawString returns the string value of a raw JSON field, or "" when the
// field is absent, null or not a string.
func rawString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// rawReasoningDetails extracts displayable text from OpenRouter's normalized
// choices[].delta.reasoning_details array. Encrypted/signature-only entries
// deliberately produce no text but still count as hidden reasoning via
// rawPresent at the call site.
func rawReasoningDetails(raw json.RawMessage) string {
	var details []struct {
		Text    string `json:"text"`
		Summary string `json:"summary"`
	}
	if json.Unmarshal(raw, &details) != nil {
		return ""
	}
	var text strings.Builder
	for _, detail := range details {
		if detail.Text != "" {
			text.WriteString(detail.Text)
		} else if detail.Summary != "" {
			text.WriteString(detail.Summary)
		}
	}
	return text.String()
}

// sseErrorMessage digs a human-readable message out of an in-stream error
// payload: an {"message": ...} object, a bare string, or raw JSON verbatim.
func sseErrorMessage(raw json.RawMessage) string {
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	if s := rawString(raw); s != "" {
		return s
	}
	msg := strings.TrimSpace(string(raw))
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return msg
}

type openAIFunctionDelta struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type openAIToolCallDelta struct {
	Index    *int                `json:"index"`
	Function openAIFunctionDelta `json:"function"`
}

// nativeToolCalls assembles tool calls streamed in the OpenAI shape.
type nativeToolCalls struct {
	calls   []*nativeToolCall
	byIndex map[int]*nativeToolCall
}

type nativeToolCall struct {
	name string
	args strings.Builder
}

// add appends one delta and returns its text for the progress counter.
func (n *nativeToolCalls) add(index *int, fn openAIFunctionDelta) string {
	var call *nativeToolCall
	switch last := len(n.calls) - 1; {
	case index != nil:
		if n.byIndex == nil {
			n.byIndex = map[int]*nativeToolCall{}
		}
		if call = n.byIndex[*index]; call == nil {
			call = &nativeToolCall{}
			n.byIndex[*index] = call
			n.calls = append(n.calls, call)
		}
	case last >= 0 && (fn.Name == "" || fn.Name == n.calls[last].name):
		call = n.calls[last]
	default:
		call = &nativeToolCall{}
		n.calls = append(n.calls, call)
	}
	if call.name == "" {
		call.name = fn.Name
	}
	piece := rawString(fn.Arguments)
	if raw := strings.TrimSpace(string(fn.Arguments)); strings.HasPrefix(raw, "{") {
		piece = raw // some servers send the arguments as an object
	}
	call.args.WriteString(piece)
	return fn.Name + piece
}

// reply renders each call as a tool_call object on its own line; the agent
// runs exactly one object and asks again when there are more.
func (n *nativeToolCalls) reply() string {
	lines := make([]string, 0, len(n.calls))
	for _, call := range n.calls {
		args := json.RawMessage(strings.TrimSpace(call.args.String()))
		if len(args) == 0 {
			args = json.RawMessage("{}")
		} else if !json.Valid(args) {
			args, _ = json.Marshal(call.args.String())
		}
		var line bytes.Buffer
		enc := json.NewEncoder(&line)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(struct {
			Type string          `json:"type"`
			Tool string          `json:"tool"`
			Args json.RawMessage `json:"args"`
		}{"tool_call", call.name, args})
		lines = append(lines, strings.TrimSpace(line.String()))
	}
	return strings.Join(lines, "\n")
}

// rawPresent reports whether a raw JSON field carried a real value (not
// absent, null or an empty string).
func rawPresent(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != `""`
}

// listOpenAIModels fetches GET {base}/models and returns the model IDs.
func listOpenAIModels(ctx context.Context, baseURL, apiKey string, headers ...map[string]string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(baseURL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for _, hs := range headers {
		for k, v := range hs {
			req.Header.Set(k, v)
		}
	}
	resp, err := metadataHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, apiError("models", resp)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	// Same 8MB bound as the ollama listing: a misconfigured base URL can point
	// at an endpoint that streams forever, and a model catalog never needs more.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// apiError extracts a short, useful message from a non-2xx API response.
func apiError(who string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return newProviderAPIError(who, resp.StatusCode, body, resp.Header.Get("Retry-After"))
}

func apiErrorBody(who string, status int, body []byte) error {
	return newProviderAPIError(who, status, body, "")
}
