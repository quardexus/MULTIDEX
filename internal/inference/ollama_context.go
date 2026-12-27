// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// ollama_context.go reports a local Ollama model's context window, so the
// agent's automatic context optimization works for Ollama as it does for LM
// Studio. Ollama never states the window in a chat response, and Multidex
// sends no num_ctx, so the server applies its own configured limit (which can
// be smaller than the model's full context window, causing longer requests to
// be truncated silently). /api/ps names the context of each loaded
// instance; that is the window of the next call while the model stays loaded.
//
// InspectContext, which the agent runs before each own model call, reads it
// and keeps it for a minute; the call reports the same fact without another
// request. Ollama has no public tokenizer, so the input is an estimate:
// calibrated by the last prompt_eval_count of the same model, otherwise a
// cautious UTF-8 byte ratio. An estimate can start proactive optimization; it
// never proves that a request fits or overflows. A model that is not loaded,
// a failed read and Ollama Cloud keep the window unknown.
package inference

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	ollamaLoadedContextTimeout  = 5 * time.Second
	ollamaLoadedContextValidity = time.Minute
	// Without an observation, three UTF-8 bytes per token conservatively
	// overestimates a typical mix of English, Cyrillic and JSON.
	ollamaUncalibratedBytesPerToken = 3
	// A calibrated ratio still varies with the content; plan with a tenth more.
	ollamaCalibrationMargin = 1.1
	// Per-call allowance for the chat template around the messages.
	ollamaTemplateAllowance = 64
)

// ollamaNow is replaced in tests.
var ollamaNow = time.Now

type ollamaContextKey struct{ base, model string }

type ollamaContextState struct {
	window              *TokenFact
	tokens, promptBytes int64
}

var ollamaContexts = struct {
	sync.Mutex
	byModel map[ollamaContextKey]ollamaContextState
}{byModel: map[ollamaContextKey]ollamaContextState{}}

func (p *ollamaProvider) contextKey() ollamaContextKey {
	return ollamaContextKey{base: strings.TrimRight(normalizeOllamaBaseURL(p.cfg.BaseURL), "/"), model: ollamaModelKey(p.cfg.Model)}
}

// ollamaModelKey compares model names the way Ollama resolves them:
// case-insensitively, with "latest" as the default tag.
func ollamaModelKey(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return ""
	}
	if !strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
		name += ":latest"
	}
	return name
}

// ollamaLoadedWindow reads the context of the loaded instance of this model
// from /api/ps. It never loads a model or changes a setting.
func (p *ollamaProvider) ollamaLoadedWindow(ctx context.Context) *TokenFact {
	if isOllamaCloudBaseURL(p.cfg.BaseURL) || isOllamaCloudModel(p.cfg.Model) {
		return nil
	}
	probe, cancel := context.WithTimeout(ctx, ollamaLoadedContextTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probe, http.MethodGet, strings.TrimRight(normalizeOllamaBaseURL(p.cfg.BaseURL), "/")+"/api/ps", nil)
	if err != nil {
		return nil
	}
	applyOllamaHeaders(req, p.cfg.APIKey, p.cfg.ExtraHeaders)
	resp, err := providerHTTPClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var loaded struct {
		Models []struct {
			Name          string `json:"name"`
			Model         string `json:"model"`
			ContextLength int64  `json:"context_length"`
		} `json:"models"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&loaded) != nil {
		return nil
	}
	want := ollamaModelKey(p.cfg.Model)
	for _, model := range loaded.Models {
		if model.ContextLength > 0 && want != "" && (ollamaModelKey(model.Name) == want || ollamaModelKey(model.Model) == want) {
			now := ollamaNow()
			observed, until := now.UnixMilli(), now.Add(ollamaLoadedContextValidity).UnixMilli()
			return &TokenFact{Tokens: model.ContextLength, Precision: "reported", Relation: "exact", Source: "ollama.ps.context_length",
				ObservedAtUnixMS: &observed, ValidUntilUnixMS: &until}
		}
	}
	return nil
}

// observedWindow is the window InspectContext read for this model, while it
// is still valid; a call reports it without another request.
func (p *ollamaProvider) observedWindow() *TokenFact {
	ollamaContexts.Lock()
	defer ollamaContexts.Unlock()
	window := ollamaContexts.byModel[p.contextKey()].window
	if window == nil || window.ValidUntilUnixMS == nil || ollamaNow().UnixMilli() >= *window.ValidUntilUnixMS {
		return nil
	}
	copy := *window
	return &copy
}

// calibrate keeps the input token count of a completed call per prompt byte.
// Ollama cuts a request that does not fit and counts only the rest, so a call
// that may have been cut measures nothing.
func (p *ollamaProvider) calibrate(promptBytes int64, usage *CompletionUsage) {
	if promptBytes <= 0 || usage == nil || usage.InputTokens == nil || *usage.InputTokens <= 0 {
		return
	}
	if window := p.observedWindow(); window == nil || promptBytes/ollamaUncalibratedBytesPerToken+ollamaTemplateAllowance > window.Tokens {
		return
	}
	ollamaContexts.Lock()
	defer ollamaContexts.Unlock()
	state := ollamaContexts.byModel[p.contextKey()]
	state.tokens, state.promptBytes = *usage.InputTokens, promptBytes
	ollamaContexts.byModel[p.contextKey()] = state
}

// ollamaPromptBytes measures the text a chat call sends.
func ollamaPromptBytes(messages []ollamaWireMessage) int64 {
	var total int64
	for _, message := range messages {
		total += int64(len(message.Role) + len(message.Content))
	}
	return total
}

// estimateInput turns the prompt size into an input token estimate.
func (p *ollamaProvider) estimateInput(promptBytes int64) *TokenFact {
	ollamaContexts.Lock()
	state := ollamaContexts.byModel[p.contextKey()]
	ollamaContexts.Unlock()
	tokens := promptBytes/ollamaUncalibratedBytesPerToken + ollamaTemplateAllowance
	source := "ollama.prompt.utf8_bytes_per_3"
	if state.tokens > 0 && state.promptBytes > 0 {
		tokens = int64(float64(promptBytes)*float64(state.tokens)/float64(state.promptBytes)*ollamaCalibrationMargin) + ollamaTemplateAllowance
		source = "ollama.prompt.calibrated_by_prompt_eval_count"
	}
	return &TokenFact{Tokens: tokens, Precision: "estimated", Relation: "estimate", Source: source}
}

// InspectContext reports the loaded window and the estimated input of the
// request as the call would send it. It is read-only (ContextInspector).
func (p *ollamaProvider) InspectContext(ctx context.Context, request Request) (ContextInspection, error) {
	if err := ctx.Err(); err != nil {
		return ContextInspection{}, err
	}
	window := p.ollamaLoadedWindow(ctx)
	if err := ctx.Err(); err != nil {
		return ContextInspection{}, err
	}
	ollamaContexts.Lock()
	state := ollamaContexts.byModel[p.contextKey()]
	state.window = window
	ollamaContexts.byModel[p.contextKey()] = state
	ollamaContexts.Unlock()
	capacity := &CallCapacity{ContextWindow: window}
	if limit := p.cfg.MaxTokens; limit > 0 {
		capacity.OutputCap = &TokenFact{Tokens: int64(limit), Precision: "configured", Relation: "exact", Source: "ollama.request.num_predict"}
	}
	result := ContextInspection{Capacity: capacity}
	if window == nil {
		if capacity.OutputCap == nil {
			result.Capacity = nil
		}
		return result, nil
	}
	system, msgs := request.System, request.Messages
	if request.ManagedTools && request.StructuredOutput == nil {
		marked := withToolProtocolReplies(ctx, request.ToolNames)
		if envelope, _ := p.ollamaReplyEnvelope(marked, nil); envelope {
			system, msgs = ollamaEnvelopeRequest(system, msgs)
		}
	}
	result.InputTokens = p.estimateInput(ollamaPromptBytes(canonicalOllamaWire(system, msgs)))
	return result, nil
}

// ollamaEnvelopeRequest is the system text and history an envelope call sends.
func ollamaEnvelopeRequest(system string, msgs []Message) (string, []Message) {
	if system == "" {
		system = strings.TrimLeft(ollamaReplyEnvelopeRules, "\n")
	} else {
		system += ollamaReplyEnvelopeRules
	}
	return system, envelopeHistory(msgs)
}
