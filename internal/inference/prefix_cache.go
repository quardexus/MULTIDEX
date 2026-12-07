// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

const PrefixCacheVersion = "system-prefix/1"

// MaxPrefixCacheSystemBytes bounds reusable static policy, not the full prompt.
const MaxPrefixCacheSystemBytes = 64 << 10

// PrefixCache permits the hosted engine to retain only the exact initial
// system text selected by the host. Owner fences mutable native state, but is
// deliberately not part of a reusable static-prefix identity. Conversation
// history, memory evidence and request IDs must never be included in System.
// The engine adds its verified weights, tokenizer, template, binary and actual
// context/backend identity before looking up any derived state.
type PrefixCache struct {
	Version       string `json:"version"`
	Kind          string `json:"kind"`
	System        string `json:"system"`
	Configuration string `json:"configuration"`
	Owner         string `json:"owner"`
}

func PrefixCacheHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// NewPrefixCache returns nil when system holds no text to cache. Trailing
// whitespace is not part of the static prefix: chat templates such as Bonsai
// 2's trim system content, so the engine's static-only probe would render
// "text" for "text\n" and could not find the prefix at all. The trimmed text
// stays an exact prefix of the full system that follows it.
// Owner must be the durable conversation ID, including for module agents and
// subagents. An instance can own several conversations; sharing its ID here
// would conflate their mutable state. Empty owners fail policy validation.
func NewPrefixCache(kind, system, configuration, owner string) *PrefixCache {
	system = strings.TrimRightFunc(system, unicode.IsSpace)
	if system == "" {
		return nil
	}
	return &PrefixCache{Version: PrefixCacheVersion, Kind: kind, System: system,
		Configuration: PrefixCacheHash(configuration), Owner: PrefixCacheHash(owner)}
}

func validatePrefixCache(cache PrefixCache, system string) error {
	kindValid := false
	switch cache.Kind {
	case "agent", "memory_select", "memory_first_note_select", "memory_recall", "memory_record", "memory_first_note_record":
		kindValid = true
	}
	validHash := func(value string) bool {
		raw, err := hex.DecodeString(value)
		return err == nil && len(raw) == sha256.Size && value == strings.ToLower(value)
	}
	if cache.Version != PrefixCacheVersion || !kindValid || cache.System == "" || len(cache.System) > MaxPrefixCacheSystemBytes ||
		!utf8.ValidString(cache.System) || !strings.HasPrefix(system, cache.System) ||
		!validHash(cache.Configuration) || !validHash(cache.Owner) || cache.Owner == PrefixCacheHash("") {
		return fmt.Errorf("invalid host-owned system prefix cache policy")
	}
	return nil
}

type prefixCacheContextKey struct{}

func withPrefixCache(ctx context.Context, cache *PrefixCache) context.Context {
	if cache == nil {
		return ctx
	}
	return context.WithValue(ctx, prefixCacheContextKey{}, *cache)
}

func prefixCacheFromContext(ctx context.Context) (PrefixCache, bool) {
	cache, ok := ctx.Value(prefixCacheContextKey{}).(PrefixCache)
	return cache, ok
}

// PrefixCacheTelemetry contains counts/timings and fixed categories only: no
// prompt, cache key, session owner, native error, or saved-memory content
// enters flow traces or call archives. Status "live" means the engine
// continued the same owner's dialog left in its native slot; "bypass" means
// the host skipped the static path (after a Stop or for a crash retry), so no
// snapshot was looked up; "parked" means the engine restored this owner's
// dialog that it had parked in RAM while another task used the slot
// (UnparkedTokens, UnparkMS). ParkedTokens/ParkMS describe another dialog this
// call parked first. ReusedTokens is the native prompt cache count for the
// final completion on every status. PromptTokens is the planned prompt size,
// or ReusedTokens+EvaluatedPromptTokens when no plan ran (live, parked,
// bypass, uncached retry, failed plan). ReplacementPrefill marks reuse of the
// clean prompt evaluated earlier in THIS call to replace an aborted reader;
// those tokens were computed, not saved by a cache hit. Its time is included
// in TotalMS and exposed separately as ReplacementPrefillMS.
type PrefixCacheTelemetry struct {
	Version                string  `json:"version"`
	Kind                   string  `json:"kind"`
	Status                 string  `json:"status"`
	PrefixTokens           int     `json:"prefixTokens"`
	PromptTokens           int     `json:"promptTokens"`
	RestoredTokens         int     `json:"restoredTokens"`
	ReusedTokens           int     `json:"reusedTokens"`
	EvaluatedPrefixTokens  int     `json:"evaluatedPrefixTokens"`
	EvaluatedPromptTokens  int     `json:"evaluatedPromptTokens"`
	SnapshotBytes          int64   `json:"snapshotBytes"`
	RestoreMS              float64 `json:"restoreMs"`
	BuildMS                float64 `json:"buildMs"`
	TotalMS                float64 `json:"totalMs"`
	Fallback               bool    `json:"fallback"`
	FallbackReason         string  `json:"fallbackReason,omitempty"`
	Bypass                 bool    `json:"bypass,omitempty"`
	ReplacementPrefill     bool    `json:"replacementPrefill,omitempty"`
	ReplacementPrefillMS   float64 `json:"replacementPrefillMs,omitempty"`
	LiveReset              string  `json:"liveReset,omitempty"`
	PersistenceUnavailable bool    `json:"persistenceUnavailable,omitempty"`
	ParkedTokens           int     `json:"parkedTokens,omitempty"`
	ParkMS                 float64 `json:"parkMs,omitempty"`
	UnparkedTokens         int     `json:"unparkedTokens,omitempty"`
	UnparkMS               float64 `json:"unparkMs,omitempty"`
}

func (t PrefixCacheTelemetry) valid() bool {
	if t.Version != PrefixCacheVersion || t.PrefixTokens < 0 || t.PromptTokens < 0 || t.RestoredTokens < 0 || t.ReusedTokens < 0 ||
		t.EvaluatedPrefixTokens < 0 || t.EvaluatedPromptTokens < 0 || t.SnapshotBytes < 0 || t.SnapshotBytes > 512<<20 || t.RestoredTokens > t.PrefixTokens ||
		t.ParkedTokens < 0 || t.UnparkedTokens < 0 || (t.UnparkedTokens > 0) != (t.Status == "parked") ||
		(t.ReplacementPrefill && (!t.Bypass || (t.Status != "bypass" && t.Status != "fallback"))) ||
		(!t.ReplacementPrefill && t.ReplacementPrefillMS != 0) {
		return false
	}
	switch t.Kind {
	case "agent", "memory_select", "memory_first_note_select", "memory_recall", "memory_record", "memory_first_note_record":
	default:
		return false
	}
	switch t.Status {
	case "miss", "memory", "disk", "live", "parked", "bypass", "fallback":
	default:
		return false
	}
	switch t.FallbackReason {
	case "", "uncached_retry", "plan_failed", "restore_failed", "build_failed":
	default:
		return false
	}
	switch t.LiveReset {
	case "", "bypass", "owner", "kind", "configuration", "epoch", "model", "context", "history":
	default:
		return false
	}
	for _, value := range []float64{t.RestoreMS, t.BuildMS, t.TotalMS, t.ParkMS, t.UnparkMS, t.ReplacementPrefillMS} {
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}
