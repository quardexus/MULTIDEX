// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// ollama.go is a native Ollama /api/chat client. Ollama's OpenAI-compatible
// /v1 facade deliberately remains handled by openai.go; selecting provider
// type "ollama" opts into native sampling controls, thinking separation,
// authoritative completion reasons and runtime token counters.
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
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type ollamaProvider struct {
	dispatchRecorder
	cfg           ProviderConfig
	effort        string
	imageMetadata effortMetadataCache

	reasoningMu sync.RWMutex
	reasoning   func(string)
	progressMu  sync.RWMutex
	progress    func(GenerationProgress)
}

var (
	_ ChatProvider                   = (*ollamaProvider)(nil)
	_ profiledChatProvider           = (*ollamaProvider)(nil)
	_ completionChatProvider         = (*ollamaProvider)(nil)
	_ profiledCompletionChatProvider = (*ollamaProvider)(nil)
	_ messageBlockProvider           = (*ollamaProvider)(nil)
	_ progressReporter               = (*ollamaProvider)(nil)
	_ reasoningReporter              = (*ollamaProvider)(nil)
)

type ollamaWireMessage struct {
	Role        string       `json:"role"`
	Content     string       `json:"content"`
	Images      []string     `json:"images,omitempty"`
	Attachments []Attachment `json:"-"`
}

type ollamaOptions struct {
	Temperature float64 `json:"temperature"`
	TopP        float64 `json:"top_p"`
	TopK        int     `json:"top_k"`
	Seed        int64   `json:"seed"`
	NumPredict  int     `json:"num_predict,omitempty"`
}

type ollamaChatRequest struct {
	Model    string              `json:"model"`
	Messages []ollamaWireMessage `json:"messages"`
	Stream   bool                `json:"stream"`
	Think    interface{}         `json:"think,omitempty"`
	Format   json.RawMessage     `json:"format,omitempty"`
	Options  ollamaOptions       `json:"options"`
}

type ollamaChatChunk struct {
	Model   json.RawMessage `json:"model"`
	Message struct {
		Role     string `json:"role"`
		Content  string `json:"content"`
		Thinking string `json:"thinking"`
		// Ollama parses the call syntax of some models itself.
		ToolCalls []openAIToolCallDelta `json:"tool_calls"`
	} `json:"message"`
	Done                  bool   `json:"done"`
	DoneReason            string `json:"done_reason"`
	PromptEvalCount       *int64 `json:"prompt_eval_count"`
	PromptEvalCachedCount *int64 `json:"prompt_eval_cached_count"`
	PromptEvalDuration    *int64 `json:"prompt_eval_duration"`
	EvalCount             *int64 `json:"eval_count"`
	EvalDuration          *int64 `json:"eval_duration"`
	Error                 string `json:"error"`
}

func newOllamaProvider(cfg ProviderConfig) *ollamaProvider {
	cfg.BaseURL = normalizeOllamaBaseURL(cfg.BaseURL)
	return &ollamaProvider{cfg: cfg}
}

func (p *ollamaProvider) Label() string           { return p.cfg.Name }
func (p *ollamaProvider) preservesMessageBlocks() {}
func (p *ollamaProvider) progressMode() string    { return "terminal" }

func (p *ollamaProvider) setReasoningSink(sink func(string)) {
	p.reasoningMu.Lock()
	p.reasoning = sink
	p.reasoningMu.Unlock()
}

func (p *ollamaProvider) setProgressSink(sink func(GenerationProgress)) {
	p.progressMu.Lock()
	p.progress = sink
	p.progressMu.Unlock()
}

func (p *ollamaProvider) reportReasoning(text string) {
	if text == "" {
		return
	}
	p.reasoningMu.RLock()
	sink := p.reasoning
	p.reasoningMu.RUnlock()
	if sink != nil {
		sink(text)
	}
}

func (p *ollamaProvider) reportProgress(progress GenerationProgress) {
	p.progressMu.RLock()
	sink := p.progress
	p.progressMu.RUnlock()
	if sink != nil {
		sink(progress)
	}
}

func (p *ollamaProvider) Stream(ctx context.Context, system string, msgs []Message, onDelta func(string)) (string, error) {
	result, err := p.StreamCompletion(ctx, system, msgs, onDelta)
	return result.Text, err
}

func (p *ollamaProvider) StreamProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (string, error) {
	result, err := p.StreamCompletionProfile(ctx, system, msgs, profile, onDelta)
	return result.Text, err
}

func (p *ollamaProvider) StreamCompletion(ctx context.Context, system string, msgs []Message, onDelta func(string)) (CompletionResult, error) {
	return p.StreamCompletionProfile(ctx, system, msgs, ProfileChat, onDelta)
}

func (p *ollamaProvider) StreamCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, onDelta func(string)) (CompletionResult, error) {
	return p.streamCompletionProfile(ctx, system, msgs, profile, nil, onDelta)
}

func (p *ollamaProvider) ValidateStructuredOutput(_ context.Context, output StructuredOutput) error {
	if err := validateStructuredOutput(output); err != nil {
		return err
	}
	if isOllamaCloudBaseURL(p.cfg.BaseURL) || isOllamaCloudModel(p.cfg.Model) {
		return fmt.Errorf("Ollama Cloud does not support structured output")
	}
	return nil
}

func (p *ollamaProvider) StreamStructuredCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, output StructuredOutput, onDelta func(string)) (CompletionResult, error) {
	if err := p.ValidateStructuredOutput(ctx, output); err != nil {
		return CompletionResult{}, err
	}
	return p.streamCompletionProfile(ctx, system, msgs, profile, &output, onDelta)
}

func (p *ollamaProvider) streamCompletionProfile(ctx context.Context, system string, msgs []Message, profile GenerationProfile, structured *StructuredOutput, onDelta func(string)) (_ CompletionResult, callErr error) {
	attachments := messageAttachments(msgs)
	var imageBody []byte
	defer func() { callErr = redactImageFailure(callErr, imageBody, attachments) }()
	if err := p.ValidateAttachments(ctx, attachments); err != nil {
		return CompletionResult{}, err
	}
	p.reportProgress(GenerationProgress{Phase: "prefill"})
	temperature, topP, topK, seed := profileSampling(profile)
	// profileSampling uses zero to mean nondeterministic. Ollama's native API
	// uses -1 for that sentinel and treats literal zero as a fixed seed.
	if seed == 0 {
		seed = -1
	}
	maxTokens := max(p.cfg.MaxTokens, 0)
	// A local tool-protocol call answers inside the reply envelope (ollama_envelope.go).
	envelope, envelopeSchema := p.ollamaReplyEnvelope(ctx, structured)
	if envelope {
		system, msgs = ollamaEnvelopeRequest(system, msgs)
	}
	payload := ollamaChatRequest{
		Model:    p.cfg.Model,
		Messages: canonicalOllamaWire(system, msgs),
		Stream:   true,
		Options: ollamaOptions{
			Temperature: temperature,
			TopP:        topP,
			TopK:        topK,
			Seed:        seed,
			NumPredict:  maxTokens,
		},
	}
	for i := range payload.Messages {
		for _, attachment := range payload.Messages[i].Attachments {
			encoded, err := attachmentBase64(ctx, attachment)
			if err != nil {
				return CompletionResult{}, err
			}
			payload.Messages[i].Images = append(payload.Messages[i].Images, encoded)
		}
	}
	if structured != nil {
		payload.Format = append(json.RawMessage(nil), structured.Schema...)
	} else if envelope {
		payload.Format = envelopeSchema
	}
	if p.effort != "" {
		payload.Think = p.effort
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return CompletionResult{}, err
	}
	if len(attachments) != 0 {
		imageBody = body
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(p.cfg.BaseURL, "/")+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return CompletionResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson")
	applyOllamaHeaders(req, p.cfg.APIKey, p.cfg.ExtraHeaders)

	var capacity *CallCapacity
	if maxTokens > 0 {
		capacity = &CallCapacity{OutputCap: &TokenFact{Tokens: int64(maxTokens), Precision: "configured", Relation: "exact", Source: "ollama.request.num_predict"}}
	}
	// The window InspectContext just read for this model (ollama_context.go).
	if window := p.observedWindow(); window != nil {
		if capacity == nil {
			capacity = &CallCapacity{}
		}
		capacity.ContextWindow = window
	}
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
	var answer ollamaEnvelopeTextStream
	var visible strings.Builder
	// partial is the text of a failed or interrupted call: with the envelope,
	// the answer text already shown rather than a JSON fragment.
	partial := func() string {
		if envelope {
			return visible.String()
		}
		return full.String()
	}
	reportedModel := ""
	var native nativeToolCalls
	var terminal ollamaChatChunk
	done := false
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
		rate := 0.0
		if elapsed := time.Since(decodeStarted).Seconds(); elapsed > 0.05 {
			rate = float64(completionTokens) / elapsed
		}
		p.reportProgress(GenerationProgress{
			Phase: "decode", CompletionTokens: completionTokens, TokensPerSecond: rate,
		})
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var chunk ollamaChatChunk
		if err := json.Unmarshal(line, &chunk); err != nil {
			return CompletionResult{ReportedModel: reportedModel, Text: partial()}, fmt.Errorf("%s: malformed Ollama stream: %w", p.cfg.Name, err)
		}
		reportedModel = latestReportedModel(reportedModel, chunk.Model)
		if chunk.Error != "" {
			return CompletionResult{ReportedModel: reportedModel, Text: partial()}, fmt.Errorf("%s: %s", p.cfg.Name, chunk.Error)
		}
		// A boundary record may carry both the last thought and first visible
		// token. Keep their order without ever mixing hidden text into Text.
		if chunk.Message.Thinking != "" {
			p.reportReasoning(chunk.Message.Thinking)
			reportDeltaProgress(chunk.Message.Thinking)
			if onDelta != nil {
				onDelta("")
			}
		}
		if chunk.Message.Content != "" {
			full.WriteString(chunk.Message.Content)
			reportDeltaProgress(chunk.Message.Content)
			if envelope {
				// Only an answer's decoded text is visible while it streams.
				shown := answer.Feed(chunk.Message.Content)
				visible.WriteString(shown)
				if onDelta != nil {
					onDelta(shown)
				}
			} else if onDelta != nil {
				onDelta(chunk.Message.Content)
			}
		}
		for _, call := range chunk.Message.ToolCalls {
			reportDeltaProgress(native.add(nil, call.Function))
			if onDelta != nil {
				onDelta("")
			}
		}
		if chunk.Done {
			terminal = chunk
			done = true
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return CompletionResult{ReportedModel: reportedModel, Text: partial()}, providerTransportError(err)
	}
	if err := ctx.Err(); err != nil {
		return CompletionResult{ReportedModel: reportedModel, Text: partial()}, err
	}
	if !done {
		return CompletionResult{ReportedModel: reportedModel, Text: partial()}, incompleteProviderStream(fmt.Sprintf("%s: Ollama stream ended without a terminal record", p.cfg.Name))
	}
	usage := terminal.completionUsage()
	p.reportTerminalProgress(usage)
	p.calibrate(ollamaPromptBytes(payload.Messages), usage)
	text := full.String()
	if envelope {
		text, _ = unwrapOllamaReplyEnvelope(text)
	}
	text, one := native.withText(text)
	return CompletionResult{ReportedModel: reportedModel, Text: text, FinishReason: terminal.DoneReason, Usage: usage, NativeCall: one}, nil
}

func (chunk ollamaChatChunk) completionUsage() *CompletionUsage {
	valid := func(value *int64) *int64 {
		if value == nil || *value < 0 {
			return nil
		}
		return value
	}
	u := &CompletionUsage{
		Source: "ollama.done", Precision: "reported", InputTokens: valid(chunk.PromptEvalCount),
		CacheReadTokens: valid(chunk.PromptEvalCachedCount), OutputTokens: valid(chunk.EvalCount),
		PrefillDurationNS: valid(chunk.PromptEvalDuration), DecodeDurationNS: valid(chunk.EvalDuration),
	}
	if u.InputTokens != nil && u.CacheReadTokens != nil && *u.CacheReadTokens > *u.InputTokens {
		u.CacheReadTokens = nil
	}
	if u.InputTokens == nil && u.CacheReadTokens == nil && u.OutputTokens == nil && u.PrefillDurationNS == nil && u.DecodeDurationNS == nil {
		return nil
	}
	return u
}

func (p *ollamaProvider) reportTerminalProgress(usage *CompletionUsage) {
	// The legacy progress shape uses zero for unknown. The result above retains
	// presence; do not invent cache misses or a physical prefill rate from it.
	u := CompletionUsage{}
	if usage != nil {
		u = *usage
	}
	count := func(value *int64) int {
		if value == nil {
			return 0
		}
		return int(*value)
	}
	promptRate := 0.0
	if u.InputTokens != nil && u.CacheReadTokens != nil {
		uncached := *u.InputTokens - *u.CacheReadTokens
		promptRate = ollamaDurationRate(&uncached, u.PrefillDurationNS)
	}
	decodeRate := ollamaDurationRate(u.OutputTokens, u.DecodeDurationNS)
	p.reportProgress(GenerationProgress{
		Phase:            "prefill",
		PromptProcessed:  count(u.InputTokens),
		PromptTotal:      count(u.InputTokens),
		PromptCached:     count(u.CacheReadTokens),
		CompletionTokens: count(u.OutputTokens),
		TokensPerSecond:  promptRate,
		Final:            true,
	})
	p.reportProgress(GenerationProgress{
		Phase:            "decode",
		PromptProcessed:  count(u.InputTokens),
		PromptTotal:      count(u.InputTokens),
		PromptCached:     count(u.CacheReadTokens),
		CompletionTokens: count(u.OutputTokens),
		TokensPerSecond:  decodeRate,
		Final:            true,
	})
}

func ollamaDurationRate(tokens, durationNS *int64) float64 {
	if tokens == nil || durationNS == nil || *tokens <= 0 || *durationNS <= 0 {
		return 0
	}
	return float64(*tokens) / (float64(*durationNS) / float64(time.Second))
}

// canonicalOllamaWire folds the trusted system text into the first user turn,
// separated by one stable marker: small local models follow it best there.
// History cannot smuggle additional system authority; only assistant
// survives as assistant and every other role is ordinary user context.
func canonicalOllamaWire(system string, msgs []Message) []ollamaWireMessage {
	history := make([]ollamaWireMessage, 0, len(msgs)+1)
	for _, msg := range msgs {
		role := "user"
		if strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
			role = "assistant"
		}
		if len(history) > 0 && history[len(history)-1].Role == role {
			history[len(history)-1].Content += "\n\n" + msg.Content
			history[len(history)-1].Attachments = append(history[len(history)-1].Attachments, msg.Attachments...)
			continue
		}
		history = append(history, ollamaWireMessage{Role: role, Content: msg.Content, Attachments: append([]Attachment(nil), msg.Attachments...)})
	}
	if system == "" {
		return history
	}
	if len(history) > 0 && history[0].Role == "user" {
		history[0].Content = system + "\n\n---\n\nUser request:\n" + history[0].Content
		return history
	}
	return append([]ollamaWireMessage{{Role: "user", Content: system}}, history...)
}

// normalizeOllamaBaseURL accepts both the native root and the legacy /v1
// preset. A trailing /v1 path segment is removed without touching an earlier
// reverse-proxy prefix (https://host/ollama/v1 -> https://host/ollama).
func normalizeOllamaBaseURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		if strings.HasSuffix(strings.ToLower(trimmed), "/v1") {
			return strings.TrimRight(trimmed[:len(trimmed)-len("/v1")], "/")
		}
		return trimmed
	}
	path := strings.TrimRight(parsed.Path, "/")
	lowerPath := strings.ToLower(path)
	for _, suffix := range []string{"/v1", "/api"} {
		if strings.HasSuffix(lowerPath, suffix) {
			path = strings.TrimRight(path[:len(path)-len(suffix)], "/")
			break
		}
	}
	parsed.Path = path
	parsed.RawPath = ""
	return strings.TrimRight(parsed.String(), "/")
}

func isOllamaCloudBaseURL(raw string) bool {
	parsed, err := url.Parse(normalizeOllamaBaseURL(raw))
	return err == nil && parsed.Scheme == "https" && strings.EqualFold(parsed.Hostname(), "ollama.com") &&
		(parsed.Port() == "" || parsed.Port() == "443") && strings.TrimRight(parsed.EscapedPath(), "/") == "" &&
		parsed.User == nil && parsed.RawQuery == "" && !parsed.ForceQuery && parsed.Fragment == ""
}

func isOllamaCloudModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	tag := model
	if index := strings.LastIndex(model, ":"); index >= 0 {
		tag = model[index+1:]
	}
	return tag == "cloud" || strings.HasSuffix(tag, "-cloud")
}

func applyOllamaHeaders(req *http.Request, apiKey string, headers map[string]string) {
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
}

// listOllamaModels fetches the native model catalogue from GET /api/tags.
func listOllamaModels(ctx context.Context, baseURL, apiKey string, headers ...map[string]string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(normalizeOllamaBaseURL(baseURL), "/")+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	var extra map[string]string
	if len(headers) > 0 {
		extra = headers[0]
	}
	applyOllamaHeaders(req, apiKey, extra)
	resp, err := metadataHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, apiError("models", resp)
	}
	var out struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(out.Models))
	models := make([]string, 0, len(out.Models))
	for _, entry := range out.Models {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			name = strings.TrimSpace(entry.Model)
		}
		if name == "" {
			continue
		}
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, name)
	}
	sort.Strings(models)
	return models, nil
}
