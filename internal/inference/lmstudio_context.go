// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// LM Studio's SDK exposes read-only template/tokenizer RPCs on /llm. Keep
// this optional protocol adapter isolated from the compatible HTTP transport.
// No model loading, settings changes, prediction or history truncation occurs.
// Unsupported SDK endpoints remain unknown, never a guessed token count.
type lmStudioContextCheck struct {
	Input, Window int64
}

var lmStudioTokenPattern = regexp.MustCompile(`^sk-lm-([a-zA-Z0-9]{8}):([a-zA-Z0-9]{20})$`)

const lmStudioContextCheckTimeout = 60 * time.Second

func (p *openAIProvider) checkLMStudioContext(ctx context.Context, messages []openAIWireMessage) (*lmStudioContextCheck, error) {
	for _, message := range messages {
		if len(message.Parts) != 0 {
			// A text-only tokenizer cannot measure image embeddings. Keep input
			// unknown until the SDK exposes a qualified multimodal count.
			return nil, fmt.Errorf("SDK multimodal token counting unavailable")
		}
	}
	raw, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	prompt := sha256.Sum256(raw)
	if check := p.facts.contextCheck(prompt); check != nil {
		return check, nil
	}
	check, err := p.countLMStudioContext(ctx, messages)
	if err == nil {
		p.facts.rememberCheck(prompt, check)
	}
	return check, err
}

func (p *openAIProvider) countLMStudioContext(ctx context.Context, messages []openAIWireMessage) (*lmStudioContextCheck, error) {
	endpoint := lmStudioMetadataURL(p.cfg.BaseURL)
	if endpoint == "" {
		return nil, fmt.Errorf("SDK endpoint unavailable")
	}
	u, _ := url.Parse(endpoint)
	u.Path = "/llm"
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	identifier, passkey := "", ""
	if p.cfg.APIKey != "" {
		parts := lmStudioTokenPattern.FindStringSubmatch(p.cfg.APIKey)
		if len(parts) != 3 {
			return nil, fmt.Errorf("SDK authentication unavailable")
		}
		identifier, passkey = parts[1], parts[2]
	} else {
		var nonce [24]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, err
		}
		identifier, passkey = hex.EncodeToString(nonce[:8]), hex.EncodeToString(nonce[8:])
	}
	// Template and tokenizer cost grows with the prompt; a large agent context
	// can take tens of seconds. An expired check leaves the count unknown.
	probeCtx, cancel := context.WithTimeout(ctx, lmStudioContextCheckTimeout)
	defer cancel()
	headers := make(http.Header)
	for k, v := range p.cfg.ExtraHeaders {
		headers.Set(k, v)
	}
	conn, _, err := websocket.Dial(probeCtx, u.String(), &websocket.DialOptions{HTTPHeader: headers, HTTPClient: providerHTTPClient})
	if err != nil {
		return nil, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(8 << 20)
	if err := wsjson.Write(probeCtx, conn, map[string]interface{}{"authVersion": 1, "clientIdentifier": identifier, "clientPasskey": passkey}); err != nil {
		return nil, err
	}
	var auth struct {
		Success bool `json:"success"`
	}
	if err := wsjson.Read(probeCtx, conn, &auth); err != nil || !auth.Success {
		return nil, fmt.Errorf("SDK authentication failed")
	}
	callID := 0
	rpc := func(endpoint string, parameter, out interface{}) error {
		callID++
		if err := wsjson.Write(probeCtx, conn, map[string]interface{}{"type": "rpcCall", "endpoint": endpoint, "callId": callID, "parameter": parameter}); err != nil {
			return err
		}
		for {
			var response struct {
				Type   string          `json:"type"`
				CallID int             `json:"callId"`
				Result json.RawMessage `json:"result"`
			}
			if err := wsjson.Read(probeCtx, conn, &response); err != nil {
				return err
			}
			if response.Type == "communicationWarning" || response.Type == "keepAliveAck" {
				continue
			}
			if response.Type != "rpcResult" || response.CallID != callID {
				return fmt.Errorf("SDK %s unavailable", endpoint)
			}
			return json.Unmarshal(response.Result, out)
		}
	}
	// Pin the loaded instance so template, tokenizer and window refer to the
	// same weights. An unload/reload invalidates the check instead of mixing facts.
	specifier := map[string]interface{}{"type": "query", "query": map[string]string{"identifier": p.cfg.Model}}
	var model struct {
		InstanceReference string `json:"instanceReference"`
	}
	if err := rpc("getModelInfo", map[string]interface{}{"specifier": specifier, "throwIfNotFound": true}, &model); err != nil || model.InstanceReference == "" {
		return nil, fmt.Errorf("loaded SDK instance unavailable")
	}
	specifier = map[string]interface{}{"type": "instanceReference", "instanceReference": model.InstanceReference}
	history := make([]interface{}, 0, len(messages))
	for _, m := range messages {
		history = append(history, map[string]interface{}{"role": m.Role, "content": []interface{}{map[string]string{"type": "text", "text": m.Content}}})
	}
	var formatted struct {
		Formatted string `json:"formatted"`
	}
	if err := rpc("applyPromptTemplate", map[string]interface{}{
		"specifier": specifier, "history": map[string]interface{}{"messages": history},
		"predictionConfigStack": map[string]interface{}{"layers": []interface{}{}}, "opts": map[string]interface{}{},
	}, &formatted); err != nil || formatted.Formatted == "" {
		return nil, fmt.Errorf("SDK prompt template unavailable")
	}
	var count struct {
		TokenCount *int64 `json:"tokenCount"`
	}
	if err := rpc("countTokens", map[string]interface{}{"specifier": specifier, "inputString": formatted.Formatted}, &count); err != nil || count.TokenCount == nil || *count.TokenCount <= 0 {
		return nil, fmt.Errorf("SDK tokenizer unavailable")
	}
	var config struct {
		Fields []struct {
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		} `json:"fields"`
	}
	if err := rpc("getLoadConfig", map[string]interface{}{"specifier": specifier}, &config); err != nil {
		return nil, err
	}
	for _, field := range config.Fields {
		if field.Key == "llm.load.contextLength" {
			var window int64
			if json.Unmarshal(field.Value, &window) == nil && window > 0 {
				return &lmStudioContextCheck{Input: *count.TokenCount, Window: window}, nil
			}
		}
	}
	return nil, fmt.Errorf("SDK loaded context unavailable")
}

func lmStudioContextError(check *lmStudioContextCheck) error {
	if check != nil && check.Input >= check.Window {
		return &ContextWindowError{InputTokens: check.Input, ContextWindow: check.Window}
	}
	return nil
}

// The SDK measures the prepared template and loaded window for this exact
// call. Limit only its wire budget; never change a saved preference, guess an
// unknown window, or carry the count across a role-adapted retry. The existing
// overflow check rejects a prompt with no room before this helper is used.
func lmStudioCallMaxTokens(configured int, check *lmStudioContextCheck) int {
	if check == nil || check.Input < 0 || check.Window <= check.Input {
		return configured
	}
	available := check.Window - check.Input
	if configured > 0 && int64(configured) <= available {
		return configured
	}
	// A wire integer must remain representable on the current architecture.
	if available > int64(int(^uint(0)>>1)) {
		return configured
	}
	return int(available)
}

// LM Studio may report a context failure inside an already-started stream.
// This is diagnosis, not proof of a pre-generation refusal: preserve the
// partial result and original failure, and never grant a retry or optimizer
// authority from these words. Unknown compatible endpoints keep their policy.
func lmStudioContextFailure(err error, recognized bool) error {
	var failure *providerFailure
	if !recognized || !errors.As(err, &failure) {
		return err
	}
	message := strings.ToLower(failure.message)
	if !strings.Contains(message, "context size has been exceeded") && !strings.Contains(message, "context size exceeded") {
		return err
	}
	return &providerFailure{message: "context_window_exceeded: " + failure.message, cause: err,
		status: failure.status, code: "context_window_exceeded", transient: false}
}
