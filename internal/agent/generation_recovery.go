// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

// LoopRecovery is presentation metadata, never model context. CallID addresses
// the rejected attempt's raw archive; AfterStep counts prior persisted steps.
type LoopRecovery struct {
	ID          string                      `json:"id"`
	AfterStep   int                         `json:"after_step"`
	Level       int                         `json:"level"`
	Profile     inference.GenerationProfile `json:"profile"`
	Temperature float64                     `json:"temperature"`
	Channel     string                      `json:"channel"`
	Trigger     string                      `json:"trigger"`
	CreatedAt   time.Time                   `json:"created_at"`
	CallID      string                      `json:"call_id"`
}

const loopRecoveryNote = "[Multidex generation retry] The preceding provider attempt was discarded because it entered a repeating cycle. It is not part of the conversation and none of its output will be used. Retry the pending response step from the authoritative context above. Follow the last non-discarded platform instruction exactly, produce one complete clean answer, and do not continue, quote, or reconstruct the discarded output."

type logicalGenerationRecovery struct {
	profile inference.GenerationProfile
	level   int
	pending bool
}

func (r *logicalGenerationRecovery) advance(provider string) bool {
	first, hot := inference.ProfileLoopRecovery, inference.ProfileLoopRecoveryHot
	if r.profile == inference.ProfileAgent || r.profile == inference.ProfileAgentLoopRecovery || r.profile == inference.ProfileAgentLoopRecoveryHot {
		first, hot = inference.ProfileAgentLoopRecovery, inference.ProfileAgentLoopRecoveryHot
	}
	current := inference.RequestedTemperature(provider, r.profile)
	for r.level < 2 {
		r.level++
		next := first
		if r.level == 2 {
			next = hot
		}
		// A tool-loop recovery may already be hotter than the ordinary answer.
		// Never lower sampling or repeat the same tier under another guard.
		if inference.RequestedTemperature(provider, next) <= current {
			continue
		}
		r.profile, r.pending = next, true
		return true
	}
	return false
}

type generationLoopTrip struct {
	channel string
	period  int
}

// Generation callbacks may use different goroutines. The lock includes their
// presentation sinks so a late callback cannot restore a quarantined draft.
type generationLoopGuard struct {
	mu                 sync.Mutex
	visible, reasoning semanticLoopDetector
	trip               *generationLoopTrip
	done               bool
	cancel             context.CancelFunc
	quarantine         func()
	quarantined        sync.Once
}

func (g *generationLoopGuard) reject(channel string, loop *modelLoop) {
	if loop == nil || g.trip != nil {
		return
	}
	g.trip = &generationLoopTrip{channel: channel, period: loop.PeriodTokens}
	g.cancel()
}

// settle writes to disk, so mu is not held. It also waits for a running write.
func (g *generationLoopGuard) settle(trip *generationLoopTrip) {
	if trip != nil {
		g.quarantined.Do(g.quarantine)
	}
}

func (g *generationLoopGuard) observe(channel, text string, sink func(string)) {
	g.settle(g.accept(channel, text, sink))
}

// accept shows text, or returns the loop that text completed.
func (g *generationLoopGuard) accept(channel, text string, sink func(string)) *generationLoopTrip {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done || g.trip != nil {
		return nil
	}
	if channel == "reasoning" {
		g.reject(channel, g.reasoning.Write(text))
	} else {
		g.reject(channel, g.visible.Write(text))
	}
	if g.trip == nil && sink != nil {
		sink(text)
	}
	return g.trip
}

func (g *generationLoopGuard) progress(sink func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.done && g.trip == nil {
		sink()
	}
}

func (g *generationLoopGuard) finish(result inference.Result) *generationLoopTrip {
	trip := g.inspect(result)
	g.settle(trip)
	return trip
}

func (g *generationLoopGuard) inspect(result inference.Result) *generationLoopTrip {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.done = true
	g.reject("reasoning", g.reasoning.Finish())
	g.reject("visible", g.visible.Finish())
	if g.trip == nil {
		// A terminal-only provider, or a provider's differing authoritative
		// final, must pass the same detector without duplicating streamed text.
		var final semanticLoopDetector
		g.reject("visible", final.Write(result.Text))
		g.reject("visible", final.Finish())
	}
	return g.trip
}

func loopRetryPermittedFinish(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "", "stop", "eos", "end_turn", "stop_sequence", "length", "max_tokens", "max_output_tokens":
		return true
	default:
		return false
	}
}

func (s *Service) quarantineGeneration(conv *conversation, run *activeTurn) {
	if s.update(conv, run, func(current *Turn, live *LiveState) {
		current.Draft, current.PendingReply = "", ""
		current.DraftTruncated, current.PendingReplyTruncated = false, false
		*live = LiveState{Stopping: live.Stopping}
	}) {
		// A crash/Stop before the retry must not resurrect the rejected draft.
		_ = s.checkpointTurn(conv, run, true)
	}
}

func (s *Service) completeWithLoopRecovery(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, base inference.Request, internalWorker bool) (result inference.Result, err error) {
	direct := strings.HasPrefix(base.Provider, "api:") || strings.HasPrefix(base.Provider, "local:") || strings.HasPrefix(base.Provider, "builtin:")
	if !direct || strings.HasPrefix(string(base.Profile), string(inference.ProfileCompact)) {
		if result, err = s.inspectGeneration(ctx, turn, base, internalWorker); err != nil {
			return result, err
		}
		return s.completeArchived(ctx, conv, run, turn, base)
	}
	if run.generationRecovery == nil {
		run.generationRecovery = &logicalGenerationRecovery{profile: base.Profile}
	}
	recovery := run.generationRecovery
	defer func() {
		var pressure *contextPressure
		if !errors.As(err, &pressure) {
			run.generationRecovery = nil
		}
	}()
	for {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		request := base
		request.Profile = recovery.profile
		if recovery.pending {
			request.Messages = append(append([]inference.Message(nil), base.Messages...), inference.Message{Role: "user", Content: loopRecoveryNote})
		}
		if result, err = s.inspectGeneration(ctx, turn, request, internalWorker); err != nil {
			return result, err
		}
		callCtx, cancel := context.WithCancel(ctx)
		guard := &generationLoopGuard{cancel: cancel, quarantine: func() { s.quarantineGeneration(conv, run) }}
		request.OnDelta = func(text string) { guard.observe("visible", text, base.OnDelta) }
		request.OnReasoning = func(text string) { guard.observe("reasoning", text, base.OnReasoning) }
		request.OnMode = func(mode string) { guard.progress(func() { base.OnMode(mode) }) }
		request.OnProgress = func(progress inference.GenerationProgress) { guard.progress(func() { base.OnProgress(progress) }) }
		var trip *generationLoopTrip
		result, err = s.completeArchivedValidated(callCtx, conv, run, turn, request, func(value inference.Result, completionErr error) error {
			trip = guard.finish(value)
			if trip == nil {
				return completionErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Stream errors (including a provider refusal without a finish
			// reason) remain authoritative. Only our child cancellation may
			// be replaced by the confirmed loop outcome.
			if completionErr != nil && !errors.Is(completionErr, context.Canceled) {
				return completionErr
			}
			if !loopRetryPermittedFinish(value.FinishReason) {
				return &Error{Code: "incomplete_response", Detail: "Provider terminated the response without accepting an answer; automatic loop retry was not attempted"}
			}
			return &Error{Code: "generation_loop", Detail: "Model output entered a repeating cycle"}
		})
		cancel()
		if trip == nil {
			return result, err
		}
		// The archive keeps the raw rejected attempt; downstream parsers,
		// commits and the next provider input receive none of its output.
		result.Text = ""
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		var classified *Error
		if !errors.As(err, &classified) || classified.Code != "generation_loop" {
			return result, err
		}
		if !recovery.advance(base.Provider) {
			return result, &Error{Code: "generation_loop", Detail: "The model kept repeating after bounded automatic retries with raised temperature; generation was stopped"}
		}
		if !s.update(conv, run, func(current *Turn, live *LiveState) {
			current.LoopRecoveries = append(current.LoopRecoveries, LoopRecovery{
				ID: fmt.Sprintf("loop-%d", len(current.LoopRecoveries)+1), AfterStep: len(current.Steps), Level: recovery.level,
				Profile: recovery.profile, Temperature: inference.RequestedTemperature(base.Provider, recovery.profile),
				Channel: trip.channel, Trigger: "loop", CreatedAt: time.Now().UTC(), CallID: current.CompletionID,
			})
			live.Phase = "loop_recovery"
		}) {
			return result, context.Canceled
		}
		if err = s.checkpointTurn(conv, run, true); err != nil {
			return result, err
		}
	}
}
