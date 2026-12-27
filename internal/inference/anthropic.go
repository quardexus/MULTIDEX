// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// anthropic.go is a streaming client for the Anthropic Messages API.
package inference

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

const (
	anthropicDefaultBaseURL = "https://api.anthropic.com"
	anthropicVersion        = "2023-06-01"
	anthropicDefaultTokens  = 16384
	anthropicThinkingTokens = 64000 // the cap also covers thinking
)

// Later Claude models refuse sampling fields and think unless told otherwise.
var earlierClaude = regexp.MustCompile(`claude-(?:[123]\b|instant|(?:opus|sonnet|haiku)-4(?:[-.][0-6]\b|-20\d{6}|@|$))`)

func laterClaude(model string) bool {
	return strings.Contains(model, "claude-") && !earlierClaude.MatchString(model)
}

type anthropicProvider struct {
	dispatchRecorder
	cfg           ProviderConfig
	effort        string
	imageMetadata effortMetadataCache

	reasoningMu sync.Mutex
	reasoning   func(string)
}

// setReasoningSink implements reasoningReporter for the panel's collapsed
// "Thinking…" spoiler (extended-thinking deltas).
func (p *anthropicProvider) setReasoningSink(sink func(string)) {
	p.reasoningMu.Lock()
	p.reasoning = sink
	p.reasoningMu.Unlock()
}

func (p *anthropicProvider) reportReasoning(text string) {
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

func newAnthropicProvider(cfg ProviderConfig) *anthropicProvider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = anthropicDefaultBaseURL
	}
	return &anthropicProvider{cfg: cfg}
}

func (p *anthropicProvider) Label() string           { return p.cfg.Name }
func (p *anthropicProvider) preservesMessageBlocks() {}

func (p *anthropicProvider) Stream(ctx context.Context, system string, msgs []Message, onDelta func(string)) (string, error) {
	result, err := p.StreamCompletion(ctx, system, msgs, onDelta)
	return result.Text, err
}

func (p *anthropicProvider) StreamProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (string, error) {
	result, err := p.StreamCompletionProfile(ctx, system, msgs, profile, onDelta)
	return result.Text, err
}

func (p *anthropicProvider) StreamCompletion(ctx context.Context, system string, msgs []Message, onDelta func(string)) (CompletionResult, error) {
	return p.StreamCompletionProfile(ctx, system, msgs, ProfileChat, onDelta)
}

func (p *anthropicProvider) StreamCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (_ CompletionResult, callErr error) {
	attachments := messageAttachments(msgs)
	var imageBody []byte
	defer func() { callErr = redactImageFailure(callErr, imageBody, attachments) }()
	if err := p.ValidateAttachments(ctx, attachments); err != nil {
		return CompletionResult{}, err
	}
	type cacheControl struct {
		Type string `json:"type"`
	}
	type textBlock struct {
		Type         string                `json:"type"`
		Text         *string               `json:"text,omitempty"`
		Source       *anthropicImageSource `json:"source,omitempty"`
		CacheControl *cacheControl         `json:"cache_control,omitempty"`
	}
	type wireMsg struct {
		Role    string      `json:"role"`
		Content []textBlock `json:"content"`
	}
	wire := make([]wireMsg, 0, len(msgs))
	for _, m := range msgs {
		role := m.Role
		if role != "user" && role != "assistant" {
			role = "user"
		}
		var blocks []textBlock
		if content := m.Content; strings.TrimSpace(content) != "" { // the API refuses empty text
			blocks = append(blocks, textBlock{Type: "text", Text: &content})
		}
		for _, attachment := range m.Attachments {
			encoded, err := attachmentBase64(ctx, attachment)
			if err != nil {
				return CompletionResult{}, err
			}
			blocks = append(blocks, textBlock{Type: "image", Source: &anthropicImageSource{Type: "base64", MediaType: attachment.MediaType, Data: encoded}})
		}
		if len(blocks) == 0 {
			continue
		}
		if len(wire) > 0 && wire[len(wire)-1].Role == role {
			wire[len(wire)-1].Content = append(wire[len(wire)-1].Content, blocks...)
		} else {
			wire = append(wire, wireMsg{Role: role, Content: blocks})
		}
	}
	later, defaultTokens := laterClaude(p.cfg.Model), anthropicDefaultTokens
	if later {
		defaultTokens = anthropicThinkingTokens
	}
	maxTokens := p.cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultTokens
	}
	payload := map[string]interface{}{
		"model":      p.cfg.Model,
		"max_tokens": maxTokens,
		"stream":     true,
		"messages":   wire,
	}
	if !later {
		temperature, _, _, _ := profileSampling(profile)
		payload["temperature"] = min(temperature, 1)
	}
	if p.effort != "" {
		payload["output_config"] = map[string]string{"effort": p.effort}
	}
	if system != "" {
		payload["system"] = []textBlock{{
			Type: "text", Text: &system, CacheControl: &cacheControl{Type: "ephemeral"},
		}}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return CompletionResult{}, err
	}
	if len(attachments) != 0 {
		imageBody = body
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(p.cfg.BaseURL, "/")+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return CompletionResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", p.cfg.APIKey)
	req.Header.Set("anthropic-version", anthropicVersion)
	for k, v := range p.cfg.ExtraHeaders {
		req.Header.Set(k, v)
	}

	capacity := &CallCapacity{OutputCap: &TokenFact{Tokens: int64(maxTokens), Precision: "configured", Relation: "exact", Source: "anthropic.request.max_tokens"}}
	if err := p.recordHTTPAttachmentDispatch(req, body, capacity, attachments); err != nil {
		return CompletionResult{}, err
	}
	resp, err := providerHTTPClient.Do(req)
	if err != nil {
		return CompletionResult{}, providerTransportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CompletionResult{}, apiError(p.cfg.Name, resp)
	}

	var full strings.Builder
	reportedModel := ""
	finishReason := ""
	usage := anthropicCompletionUsage{}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var ev struct {
			Type  string `json:"type"`
			Delta struct {
				Type       string `json:"type"`
				Text       string `json:"text"`
				Thinking   string `json:"thinking"`
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			Error   json.RawMessage `json:"error"`
			Usage   json.RawMessage `json:"usage"`
			Message struct {
				Model json.RawMessage `json:"model"`
				Usage json.RawMessage `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "message_start":
			reportedModel = latestReportedModel(reportedModel, ev.Message.Model)
			usage.merge(ev.Message.Usage, false)
		case "content_block_delta":
			switch {
			case ev.Delta.Type == "text_delta" && ev.Delta.Text != "":
				full.WriteString(ev.Delta.Text)
				onDelta(ev.Delta.Text)
			case ev.Delta.Type == "thinking_delta":
				// Extended-thinking deltas are not part of the reply; the
				// text feeds the panel's collapsed "Thinking…" spoiler, and
				// the empty delta counts as one hidden token for the speed
				// readout without adding visible text.
				p.reportReasoning(ev.Delta.Thinking)
				onDelta("")
			}
		case "message_delta":
			usage.merge(ev.Usage, true)
			if ev.Delta.StopReason != "" {
				finishReason = ev.Delta.StopReason
			}
		case "error":
			return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason}, providerStreamError("anthropic", ev.Error)
		case "message_stop":
			if err := ctx.Err(); err != nil {
				return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason}, err
			}
			return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason, Usage: usage.result()}, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason}, providerTransportError(err)
	}
	if err := ctx.Err(); err != nil {
		return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason}, err
	}
	return CompletionResult{ReportedModel: reportedModel, Text: full.String(), FinishReason: finishReason}, incompleteProviderStream(fmt.Sprintf("%s: Anthropic stream ended before message_stop", p.cfg.Name))
}

type anthropicCompletionUsage struct {
	uncached, cacheWrite, cacheRead, output *int64
}

func (u *anthropicCompletionUsage) merge(raw json.RawMessage, outputFinal bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return
	}
	// Counts are cumulative, not deltas. Missing fields keep earlier counts;
	// present but invalid fields invalidate them instead of inventing zero.
	for key, dest := range map[string]**int64{
		"input_tokens": &u.uncached, "cache_creation_input_tokens": &u.cacheWrite,
		"cache_read_input_tokens": &u.cacheRead,
	} {
		if value, exists := fields[key]; exists {
			*dest = optionalUsageCount(value)
		}
	}
	if value, exists := fields["output_tokens"]; outputFinal && exists {
		u.output = optionalUsageCount(value)
	}
}

func (u *anthropicCompletionUsage) result() *CompletionUsage {
	if u.uncached == nil && u.cacheWrite == nil && u.cacheRead == nil && u.output == nil {
		return nil
	}
	result := &CompletionUsage{Source: "anthropic.message_stop", Precision: "reported", UncachedInputTokens: u.uncached,
		CacheWriteTokens: u.cacheWrite, CacheReadTokens: u.cacheRead, OutputTokens: u.output}
	// Anthropic input_tokens excludes cache reads and creation. Total context
	// input is known only when all components are present and the sum fits.
	if u.uncached != nil && u.cacheWrite != nil && u.cacheRead != nil &&
		*u.uncached <= math.MaxInt64-*u.cacheWrite &&
		*u.uncached+*u.cacheWrite <= math.MaxInt64-*u.cacheRead {
		total := *u.uncached + *u.cacheWrite + *u.cacheRead
		result.InputTokens = &total
	}
	return result
}

// listAnthropicModels fetches GET /v1/models and returns the model IDs.
func listAnthropicModels(ctx context.Context, baseURL, apiKey string, extraHeaders map[string]string) ([]string, error) {
	if baseURL == "" {
		baseURL = anthropicDefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(baseURL, "/")+"/v1/models?limit=1000", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", anthropicVersion)
	for name, value := range extraHeaders {
		req.Header.Set(name, value)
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
