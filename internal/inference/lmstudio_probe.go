// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	lmStudioMetadataTTL      = 30 * time.Second
	lmStudioNegativeTTL      = 5 * time.Second
	lmStudioMetadataMaxBytes = 2 << 20
	// Mandatory structured-output qualification must tolerate a busy model
	// server. Optional UI/capacity probes retain their short metadata budget.
	lmStudioStructuredMetadataTimeout = 15 * time.Second
)

// A provider is resolved for one immutable configuration/model. Its cache is
// private to that instance, never a shared sink for concurrent completions.
type lmStudioMetadataCache struct {
	mu         sync.Mutex
	value      LMStudioNativeMetadata
	observedAt time.Time
	until      time.Time
	failure    error
	budget     time.Duration
	inFlight   chan struct{}
}

// Only the conventional compatible /v1 base has an unambiguous native path.
// Do not guess custom proxy paths, another host/port, or probe official OpenAI.
func lmStudioMetadataURL(base string) string {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		strings.EqualFold(u.Hostname(), "api.openai.com") || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.TrimRight(u.EscapedPath(), "/") != "/v1" {
		return ""
	}
	u.Path, u.RawPath = "/api/v1/models", ""
	return u.String()
}

func (p *openAIProvider) lmStudioMetadata(ctx context.Context) (LMStudioNativeMetadata, time.Time, time.Time) {
	value, observed, until, _ := p.lmStudioMetadataWithBudget(ctx, metadataDialTimeout)
	return value, observed, until
}

func (p *openAIProvider) lmStudioMetadataWithBudget(ctx context.Context, budget time.Duration) (LMStudioNativeMetadata, time.Time, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return LMStudioNativeMetadata{}, time.Time{}, time.Time{}, err
	}
	endpoint := lmStudioMetadataURL(p.cfg.BaseURL)
	if endpoint == "" {
		return LMStudioNativeMetadata{}, time.Time{}, time.Time{}, nil
	}
	// The budget includes waiting for another probe. Never hold the cache mutex
	// over HTTP: a short optional caller must be able to cancel while mandatory
	// qualification is still waiting for a busy provider.
	probeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for {
		if err := probeCtx.Err(); err != nil {
			return LMStudioNativeMetadata{}, time.Time{}, time.Time{}, lmStudioMetadataRequestFailure(probeCtx, err)
		}
		p.nativeMetadata.mu.Lock()
		// A failed short optional probe is not proof that the mandatory route is
		// unsupported. A larger qualification may reread metadata, never replay
		// inference or reuse expired positive evidence.
		retryShortTimeout := errors.Is(p.nativeMetadata.failure, context.DeadlineExceeded) && budget > p.nativeMetadata.budget
		if time.Now().Before(p.nativeMetadata.until) && !retryShortTimeout {
			value, observed, until, err := p.nativeMetadata.value, p.nativeMetadata.observedAt, p.nativeMetadata.until, p.nativeMetadata.failure
			p.nativeMetadata.mu.Unlock()
			return value, observed, until, err
		}
		if inFlight := p.nativeMetadata.inFlight; inFlight != nil {
			p.nativeMetadata.mu.Unlock()
			select {
			case <-inFlight:
				continue
			case <-probeCtx.Done():
				return LMStudioNativeMetadata{}, time.Time{}, time.Time{}, lmStudioMetadataRequestFailure(probeCtx, probeCtx.Err())
			}
		}
		inFlight := make(chan struct{})
		p.nativeMetadata.inFlight = inFlight
		p.nativeMetadata.mu.Unlock()

		value, probeErr := p.probeLMStudioMetadata(probeCtx, endpoint)
		if err := probeCtx.Err(); err != nil {
			value, probeErr = LMStudioNativeMetadata{}, lmStudioMetadataRequestFailure(probeCtx, err)
		}
		ttl := lmStudioNegativeTTL
		if value.Recognized {
			ttl = lmStudioMetadataTTL
		}
		observed := time.Now()
		until := observed.Add(ttl)
		p.nativeMetadata.mu.Lock()
		// Caller cancellation is not negative capability evidence for others.
		if ctx.Err() == nil {
			p.nativeMetadata.value, p.nativeMetadata.observedAt, p.nativeMetadata.until = value, observed, until
			p.nativeMetadata.failure, p.nativeMetadata.budget = probeErr, budget
		}
		p.nativeMetadata.inFlight = nil
		close(inFlight)
		p.nativeMetadata.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return LMStudioNativeMetadata{}, time.Time{}, time.Time{}, err
		}
		return value, observed, until, probeErr
	}
}

func (p *openAIProvider) probeLMStudioMetadata(ctx context.Context, endpoint string) (LMStudioNativeMetadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return LMStudioNativeMetadata{}, errors.New("provider model metadata request could not be prepared")
	}
	if p.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	for key, value := range p.cfg.ExtraHeaders {
		req.Header.Set(key, value)
	}
	resp, err := metadataHTTPClient.Do(req)
	if err != nil {
		return LMStudioNativeMetadata{}, lmStudioMetadataRequestFailure(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return LMStudioNativeMetadata{}, fmt.Errorf("provider model metadata endpoint returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, lmStudioMetadataMaxBytes+1))
	if err != nil {
		return LMStudioNativeMetadata{}, lmStudioMetadataRequestFailure(ctx, err)
	}
	if len(raw) > lmStudioMetadataMaxBytes {
		return LMStudioNativeMetadata{}, errors.New("provider model metadata exceeds the response size limit")
	}
	if !json.Valid(raw) {
		return LMStudioNativeMetadata{}, errors.New("provider model metadata is not valid JSON")
	}
	return ParseLMStudioNativeMetadata(raw, p.cfg.Model), nil
}

func lmStudioMetadataRequestFailure(ctx context.Context, err error) error {
	// Do not retain transport error text or response bodies: either can contain
	// credentials, proxy URLs or server diagnostics unrelated to capability.
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var timeout interface{ Timeout() bool }
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return fmt.Errorf("provider model metadata request timed out: %w", context.DeadlineExceeded)
	}
	return errors.New("provider model metadata request failed")
}
