// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

type QuotaWait struct {
	ID              string     `json:"id"`
	Provider        string     `json:"provider"`
	Kind            string     `json:"kind"`
	Message         string     `json:"message"`
	State           string     `json:"state"`
	ResetAt         *time.Time `json:"reset_at,omitempty"`
	NextRetryAt     *time.Time `json:"next_retry_at,omitempty"`
	Attempt         int        `json:"attempt"`
	IntervalMinutes int        `json:"interval_minutes"`
	RetrySafe       bool       `json:"retry_safe"`
	CallID          string     `json:"call_id"`
	AfterStep       int        `json:"after_step"`
	CreatedAt       time.Time  `json:"created_at"`
}

func cloneQuotaWait(q *QuotaWait) *QuotaWait {
	if q == nil {
		return nil
	}
	copy := *q
	if q.ResetAt != nil {
		value := *q.ResetAt
		copy.ResetAt = &value
	}
	if q.NextRetryAt != nil {
		value := *q.NextRetryAt
		copy.NextRetryAt = &value
	}
	return &copy
}

// Only a pending generation is retained here. It is never exposed as transcript
// or fed back as assistant output, and is deleted after recovery/cancellation.
// Messages contain attachment IDs; their process-local paths are not serialized.
type quotaCheckpoint struct {
	Schema      string                      `json:"schema"`
	Binding     string                      `json:"binding"`
	System      string                      `json:"system"`
	Messages    []inference.Message         `json:"messages"`
	Profile     inference.GenerationProfile `json:"profile"`
	Tools       bool                        `json:"tools"`
	NativeStart int                         `json:"native_start"`
	Native      *quotaNativeRetry           `json:"native,omitempty"`
	Loop        *quotaToolLoop              `json:"loop,omitempty"`
}

type quotaToolLoop struct {
	Actions               int                    `json:"actions"`
	Corrections           int                    `json:"corrections"`
	ReadRetries           int                    `json:"read_retries"`
	PreviousSchemaInvalid string                 `json:"previous_schema_invalid,omitempty"`
	Uncertain             map[string]bool        `json:"uncertain,omitempty"`
	Refused               map[string]bool        `json:"refused,omitempty"`
	DiscoverySeen         map[string]bool        `json:"discovery_seen,omitempty"`
	DiscoveryFailed       map[string]ToolRequest `json:"discovery_failed,omitempty"`
	ReadKey               string                 `json:"read_key,omitempty"`
	ReadResult            string                 `json:"read_result,omitempty"`
	ReadRef               string                 `json:"read_ref,omitempty"`
	ReadRepeats           int                    `json:"read_repeats"`
	AutomaticAttempted    bool                   `json:"automatic_attempted"`
	AutomaticBlocked      bool                   `json:"automatic_blocked"`
	PlanReviewAttempted   bool                   `json:"plan_review_attempted,omitempty"`
	PlanReviewPending     bool                   `json:"plan_review_pending,omitempty"`
	PlanReviewAfterStep   int                    `json:"plan_review_after_step,omitempty"`
	PlanReviewCandidate   string                 `json:"plan_review_candidate,omitempty"`
	FinalCode             string                 `json:"final_code,omitempty"`
	FinalDetail           string                 `json:"final_detail,omitempty"`
}

func quotaTurnBinding(turn Turn) string {
	value := struct {
		ID, Request, Provider, Model, Effort, Text, Mode string
		Number                                           uint64
		Attachments                                      []Attachment
		Steps                                            []ToolStep
		Steering                                         []SteeringInput
		Flow                                             *FlowPin
	}{turn.ID, turn.RequestID, turn.Provider, turn.Model, turn.Effort, turn.Text, turn.Mode, turn.Number, turn.Attachments, turn.Steps, turn.Steering, turn.Flow}
	raw, _ := json.Marshal(value)
	if turn.Fallback != nil || turn.FallbackSwitch != nil {
		raw, _ = json.Marshal(struct {
			Turn     json.RawMessage
			Fallback *FallbackRoute
			Switch   *FallbackSwitch
		}{raw, turn.Fallback, turn.FallbackSwitch})
	}
	if turn.ExecutionEffort != nil {
		// Preserve existing checkpoint hashes when no override was admitted.
		raw, _ = json.Marshal(struct {
			Turn            json.RawMessage
			ExecutionEffort string
		}{raw, *turn.ExecutionEffort})
	}
	return sha256Hex(raw)
}

func quotaCheckpointBinding(turn Turn, cp *quotaCheckpoint) string {
	copy := *cp
	copy.Binding = ""
	raw, _ := json.Marshal(struct {
		Turn       string
		Checkpoint quotaCheckpoint
	}{quotaTurnBinding(turn), copy})
	return sha256Hex(raw)
}

// The saved checkpoint system is not a resume condition: a resumed call runs
// under the conversation's current root, as its next turn would.
func resumableQuotaTurn(turn Turn) bool {
	q, cp := turn.QuotaWait, turn.quotaPending
	if turn.State != "running" || turn.Cause != "" || q == nil || !q.RetrySafe || (q.State != "waiting" && q.State != "paused") || cp == nil || cp.Schema != "mdx-agent-quota-checkpoint/1" || cp.Binding != quotaCheckpointBinding(turn, cp) || len(cp.Messages) == 0 || cp.NativeStart < 0 || cp.NativeStart > len(cp.Messages) || q.Provider != executionRoute(turn).Provider || q.AfterStep != len(turn.Steps) || !validQuotaInterval(q.IntervalMinutes) || q.Attempt < 1 || q.ID == "" {
		return false
	}
	if !quotaProvider(executionRoute(turn).Provider) || isToolsMode(turn.Mode) && (cp.Loop == nil || cp.Loop.Actions < len(turn.Steps) || cp.Loop.Corrections < 0 || cp.Loop.ReadRetries < 0) {
		return false
	}
	if loop := cp.Loop; loop != nil && (loop.PlanReviewAfterStep < 0 || loop.PlanReviewAfterStep > len(turn.Steps) || !loop.PlanReviewAttempted && (loop.PlanReviewPending || loop.PlanReviewAfterStep != 0 || loop.PlanReviewCandidate != "") || len(loop.PlanReviewCandidate) > maxOutputBytes) {
		return false
	}
	for _, step := range turn.Steps {
		if step.State == "running" || step.State == "intent" || step.Receipt == nil {
			return false
		}
	}
	return true
}

func blockRestartedQuota(turn *Turn) {
	if turn.QuotaWait == nil || turn.quotaPending == nil {
		return
	}
	turn.QuotaWait = cloneQuotaWait(turn.QuotaWait)
	turn.QuotaWait.State, turn.QuotaWait.RetrySafe, turn.QuotaWait.NextRetryAt = "blocked", false, nil
	turn.QuotaWait.Message = "Automatic continuation was not restored: the last delivery or its saved continuation could not be confirmed."
	turn.quotaPending = nil
}

func finalizeQuotaTurn(turn *Turn, cause string) {
	if turn.QuotaWait == nil {
		return
	}
	q := cloneQuotaWait(turn.QuotaWait)
	if q.State == "waiting" || q.State == "paused" || q.State == "retrying" {
		q.State, q.NextRetryAt = "cancelled", nil
		if cause == "provider_quota" {
			q.State, q.RetrySafe = "blocked", false
		}
	}
	turn.QuotaWait, turn.quotaPending = q, nil
}

func quotaProvider(provider string) bool {
	return provider == "cli:claude" || provider == "cli:codex" || provider == "cli:agy"
}
func (s *Service) quotaTime() time.Time {
	if s.quotaNow != nil {
		return s.quotaNow().UTC()
	}
	return time.Now().Round(0).UTC()
}

// quotaClockCheck is how often a wait looks at the wall clock: timers stand still
// while the computer sleeps.
const quotaClockCheck = time.Minute

func (s *Service) newQuotaTimer(delay time.Duration) (<-chan time.Time, func()) {
	if s.quotaTimer != nil {
		return s.quotaTimer(delay)
	}
	timer := time.NewTimer(min(delay, cmp.Or(s.quotaCheck, quotaClockCheck)))
	return timer.C, func() { timer.Stop() }
}

func quotaDelayMinutes(baseline, attempt int) int {
	for index, value := range quotaIntervals {
		if value == baseline {
			return quotaIntervals[min(len(quotaIntervals)-1, index+max(0, attempt-1))]
		}
	}
	return 60
}

func quotaNextRetry(q *QuotaWait, baseline int, now time.Time) time.Time {
	if q.ResetAt != nil && q.ResetAt.After(now) {
		return q.ResetAt.UTC().Add(max(time.Duration(0), time.Second-q.ResetAt.Sub(now)))
	}
	// An expired/repeated reset is not permission to hammer the provider.
	return now.Add(time.Duration(baseline) * time.Minute)
}

func (s *Service) saveQuotaState(conv *conversation, run *activeTurn, q *QuotaWait, cp *quotaCheckpoint) error {
	if !s.update(conv, run, func(turn *Turn, live *LiveState) {
		turn.QuotaWait, turn.quotaPending = cloneQuotaWait(q), cp
		live.ProviderRetry = nil
		live.PromptProcessed, live.PromptTotal, live.PromptCached, live.CompletionTokens, live.TokensPerSecond = 0, 0, 0, 0, 0
		live.PromptPrepared = 0
		live.ProgressMode = ""
		if q.State == "waiting" || q.State == "paused" {
			live.Phase = "quota_wait"
		} else if q.State == "retrying" {
			live.Phase = "quota_retry"
		}
	}) {
		return context.Canceled
	}
	return s.checkpointTurn(conv, run, true)
}

// An unused fallback bypasses primary quota waiting. If the outer task cannot
// switch safely, retain the same terminal diagnostic card as an ordinary
// blocked quota. This record has no checkpoint, timer or dispatch permission.
func (s *Service) saveBlockedFallbackQuota(conv *conversation, run *activeTurn, quota *inference.CLIQuotaError) error {
	conv.mu.Lock()
	if conv.active != run || len(conv.turns) == 0 {
		conv.mu.Unlock()
		return context.Canceled
	}
	turn := conv.turns[len(conv.turns)-1]
	if turn.FallbackSwitch != nil || !quotaProvider(turn.Provider) {
		conv.mu.Unlock()
		return nil
	}
	s.loadQuotaSettingsLocked(conv)
	interval := conv.quotaSettings.IntervalMinutes
	q := cloneQuotaWait(turn.QuotaWait)
	conv.mu.Unlock()
	if q == nil {
		id, err := newID()
		if err != nil {
			return err
		}
		q = &QuotaWait{ID: "quota-" + id, Provider: turn.Provider, CreatedAt: s.quotaTime()}
	}
	q.Kind, q.Message, q.ResetAt = quota.Kind, quota.Error(), quota.ResetAt
	q.Message, _ = clipUTF8(q.Message, 2048)
	q.Attempt++
	q.IntervalMinutes, q.AfterStep, q.CallID = interval, len(turn.Steps), turn.CompletionID
	q.State, q.RetrySafe, q.NextRetryAt = "blocked", false, nil
	return s.saveQuotaState(conv, run, q, nil)
}

func (s *Service) waitQuota(ctx context.Context, conv *conversation, run *activeTurn, q *QuotaWait, cp *quotaCheckpoint) error {
	conv.mu.Lock()
	if run.quotaWake == nil {
		run.quotaWake = make(chan struct{}, 1)
	}
	wake := run.quotaWake
	conv.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		conv.mu.Lock()
		s.loadQuotaSettingsLocked(conv)
		settings, settingsError := conv.quotaSettings, conv.quotaSettingsError
		conv.mu.Unlock()
		if settingsError != "" {
			return &Error{Code: "storage", Detail: settingsError}
		}
		changed := false
		if q.IntervalMinutes != settings.IntervalMinutes {
			q.IntervalMinutes, q.NextRetryAt = settings.IntervalMinutes, nil
			changed = true
		}
		if !settings.AutoContinue {
			if q.State != "paused" || q.NextRetryAt != nil {
				q.State, q.NextRetryAt, changed = "paused", nil, true
			}
		} else {
			if q.NextRetryAt == nil {
				next := quotaNextRetry(q, settings.IntervalMinutes, s.quotaTime())
				q.NextRetryAt, changed = &next, true
			}
			if q.State != "waiting" {
				q.State, changed = "waiting", true
			}
		}
		if changed {
			if err := s.saveQuotaState(conv, run, q, cp); err != nil {
				return err
			}
		}
		if !settings.AutoContinue {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wake:
				continue
			}
		}
		delay := q.NextRetryAt.Sub(s.quotaTime())
		if delay <= 0 {
			// This write-ahead barrier makes a crash during dispatch uncertain,
			// never another automatic delivery after host restart.
			claimed, err := s.claimQuotaRetry(ctx, conv, run, q, cp, settings.Revision)
			if err != nil || claimed {
				return err
			}
			continue
		}
		timer, stop := s.newQuotaTimer(delay)
		select {
		case <-ctx.Done():
			stop()
			return ctx.Err()
		case <-wake:
			stop()
		case <-timer:
			stop()
		}
	}
}

// The preference revision and dispatch checkpoint share one linearization
// point. A confirmed OFF before this claim cannot be followed by a stale timer
// dispatch. OFF after it affects subsequent attempts, not an admitted CLI call.
func (s *Service) claimQuotaRetry(ctx context.Context, conv *conversation, run *activeTurn, q *QuotaWait, cp *quotaCheckpoint, settingsRevision uint64) (bool, error) {
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return false, context.Canceled
	}
	conv.writes.Lock()
	conv.mu.Lock()
	if conv.active != run || conv.live.Stopping || ctx.Err() != nil {
		conv.mu.Unlock()
		conv.writes.Unlock()
		s.admissions.RUnlock()
		return false, context.Canceled
	}
	if !conv.quotaSettings.AutoContinue || conv.quotaSettings.Revision != settingsRevision {
		conv.mu.Unlock()
		conv.writes.Unlock()
		s.admissions.RUnlock()
		return false, nil
	}
	turn := conv.turns[len(conv.turns)-1]
	copy := cloneQuotaWait(q)
	copy.State, copy.NextRetryAt = "retrying", nil
	turn.QuotaWait, turn.quotaPending, turn.Revision = copy, cp, conv.revision+1
	err := s.store.save(conv.meta.ID, turn)
	if err != nil {
		conv.storageError, run.cause = err.Error(), "storage_error"
		run.cancel()
	} else {
		conv.turns[len(conv.turns)-1] = turn
		conv.revision, conv.durable = turn.Revision, turn.Revision
		conv.live.Phase = "quota_retry"
		*q = *copy
	}
	event := Event{SessionID: conv.meta.ID, TurnID: run.id, Revision: conv.revision}
	conv.mu.Unlock()
	conv.writes.Unlock()
	s.admissions.RUnlock()
	if err == nil {
		s.publish(event)
	}
	return err == nil, err
}

func (s *Service) generate(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, system string, messages []inference.Message, tools bool) (inference.Result, error) {
	// Read once per new call, after its steering safe point. All retries below
	// retain this exact effort, just like the pinned input and native context.
	turn = executionTurnForCall(conv, run, turn)
	var q *QuotaWait
	var cp *quotaCheckpoint
	if resume := run.quotaResume; resume != nil {
		run.quotaResume = nil
		cp = resume
		conv.mu.Lock()
		q = cloneQuotaWait(conv.turns[len(conv.turns)-1].QuotaWait)
		conv.mu.Unlock()
		turn.RequestedProfile = cp.Profile
		if s.nativeEnabled() && !systemWorker(conv.meta) && cp.Native == nil {
			return inference.Result{}, quotaResumeError("native continuation proof is missing")
		}
		if err := s.waitQuota(ctx, conv, run, q, cp); err != nil {
			return inference.Result{}, err
		}
	}
	for {
		result, err := s.generateAttempt(ctx, conv, run, turn, system, messages, tools)
		run.fallbackInferenceFailed = err != nil
		quota := inference.CLIQuotaFromError(err)
		if quota != nil && s.memoryWorkerConversation(conv) {
			return result, err
		}
		// A configured, unused fallback is considered by the outer task loop
		// before creating a long-lived wait on the primary route.
		if quota != nil && turn.Fallback != nil && turn.FallbackSwitch == nil && ctx.Err() == nil {
			return result, err
		}
		if quota == nil || !quotaProvider(turn.Provider) || ctx.Err() != nil {
			if q != nil && err == nil {
				q.State, q.NextRetryAt = "resolved", nil
				if saveErr := s.saveQuotaState(conv, run, q, nil); saveErr != nil {
					return result, saveErr
				}
			}
			return result, err
		}
		conv.mu.Lock()
		current := conv.turns[len(conv.turns)-1]
		s.loadQuotaSettingsLocked(conv)
		settings := conv.quotaSettings
		conv.mu.Unlock()
		if q == nil {
			id, idErr := newID()
			if idErr != nil {
				return result, idErr
			}
			q = &QuotaWait{ID: "quota-" + id, Provider: turn.Provider, CreatedAt: s.quotaTime()}
		}
		q.Kind, q.Message, q.ResetAt = quota.Kind, quota.Error(), quota.ResetAt
		q.Message, _ = clipUTF8(q.Message, 2048)
		q.Attempt++
		if q.Attempt > 1 && (q.ResetAt == nil || !q.ResetAt.After(s.quotaTime())) {
			var settingsErr error
			settings, settingsErr = s.advanceQuotaInterval(conv)
			if settingsErr != nil {
				return result, settingsErr
			}
		}
		q.IntervalMinutes, q.AfterStep, q.CallID = settings.IntervalMinutes, len(current.Steps), current.CompletionID
		// Native continuation additionally requires the binding checkpoint made
		// by completeNative. Isolated calls may repeat only a rejected request.
		q.RetrySafe = quota.RetryMode != "" && result.Text == "" && current.Draft == "" && (run.quotaNative != nil || quota.RetryMode == "unsubmitted" && (!s.nativeEnabled() || systemWorker(conv.meta)))
		q.State, q.NextRetryAt = "blocked", nil
		cp = nil
		if q.RetrySafe {
			q.State = "paused"
			if settings.AutoContinue {
				q.State = "waiting"
				next := quotaNextRetry(q, settings.IntervalMinutes, s.quotaTime())
				q.NextRetryAt = &next
			}
			cp = &quotaCheckpoint{Schema: "mdx-agent-quota-checkpoint/1", System: system, Messages: messages, Profile: turn.RequestedProfile, Tools: tools, NativeStart: run.nativeStart, Native: run.quotaNative, Loop: run.quotaLoop}
			cp.Binding = quotaCheckpointBinding(current, cp)
		}
		if saveErr := s.saveQuotaState(conv, run, q, cp); saveErr != nil {
			return result, saveErr
		}
		if !q.RetrySafe {
			return result, err
		}
		if waitErr := s.waitQuota(ctx, conv, run, q, cp); waitErr != nil {
			return result, waitErr
		}
	}
}

// Called only after the host's tools/provider adapters are wired. New itself
// remains disk-only, and a pending accepted turn fences later admissions.
func (s *Service) ResumeQuotaWaits() {
	s.mu.RLock()
	conversations := make([]*conversation, 0, len(s.sessions))
	for _, conv := range s.sessions {
		conversations = append(conversations, conv)
	}
	s.mu.RUnlock()
	for _, conv := range conversations {
		s.admissions.RLock()
		if s.isClosed() {
			s.admissions.RUnlock()
			return
		}
		if s.sessionDeleted(conv.meta.ID) {
			s.admissions.RUnlock()
			continue
		}
		conv.writes.Lock()
		conv.mu.Lock()
		if conv.active != nil || conv.storageError != "" || conv.meta.Internal != nil || len(conv.turns) == 0 {
			conv.mu.Unlock()
			conv.writes.Unlock()
			s.admissions.RUnlock()
			continue
		}
		turn := conv.turns[len(conv.turns)-1]
		if !resumableQuotaTurn(turn) {
			conv.mu.Unlock()
			conv.writes.Unlock()
			s.admissions.RUnlock()
			continue
		}
		cp := turn.quotaPending
		ctx, cancel := context.WithCancel(s.ctx)
		run := &activeTurn{id: turn.ID, cancel: cancel, done: make(chan struct{}), nativeStart: cp.NativeStart, quotaNative: cp.Native, quotaLoop: cp.Loop, quotaResume: cp}
		conv.active = run
		conv.live.Phase = "quota_wait"
		// The saved checkpoint keeps the messages; the system is the current
		// root of the conversation. A native session still continues
		// its exact pending packet under the system text it holds.
		system := conv.meta.System
		conv.mu.Unlock()
		conv.writes.Unlock()
		s.admissions.RUnlock()
		go s.run(ctx, conv, run, turn, system, cp.Messages)
	}
}

func quotaResumeError(detail string) error {
	return &Error{Code: "provider_quota", Detail: fmt.Sprintf("Automatic quota continuation blocked: %s", detail)}
}
