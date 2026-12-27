// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
)

// completionJournal batches adjacent stream fragments without losing their
// order across fields. The disk writer owns durability and immutable sealing.
type completionJournal struct {
	mu            sync.Mutex
	writer        completionArchiveSink
	admit         func(func() error) error
	field         string
	pending       strings.Builder
	tails         map[string]string
	lastFlush     time.Time
	flushTimer    *time.Timer
	onError       func(error)
	err           error
	closed        bool
	attempts      uint64
	opaque        bool
	reasoning     bool
	reasoningTime reasoningClock
	mode          string
	progress      *inference.GenerationProgress
}

// completionArchiveSink is where one call's journal goes: the call archive,
// or nowhere for an internal session kept in memory (internal_sessions.go).
type completionArchiveSink interface {
	Append(field, text string) error
	Dispatch(attempt uint64, transport string, data json.RawMessage, capacity *inference.CallCapacity) error
	Seal(terminal json.RawMessage) error
	Prefix() ArchivePrefix
	Close() error
}

const completionFlushInterval = 250 * time.Millisecond

// A provider can go quiet after a small fragment. Persist that fragment on a
// timer instead of relying on another callback to notice the elapsed interval.
// This timer only flushes local bytes; it never ends or retries inference.
func (j *completionJournal) scheduleFlush() {
	if j.closed || j.err != nil || j.pending.Len() == 0 || j.flushTimer != nil {
		return
	}
	delay := max(time.Duration(0), completionFlushInterval-time.Since(j.lastFlush))
	j.flushTimer = time.AfterFunc(delay, func() {
		j.mu.Lock()
		j.flushTimer = nil
		if j.closed || j.err != nil {
			j.mu.Unlock()
			return
		}
		err := j.flush()
		j.mu.Unlock()
		if err != nil && j.onError != nil {
			j.onError(err)
		}
	})
}

func (j *completionJournal) remember(err error) error {
	if j.err == nil && err != nil {
		j.err = err
	}
	return j.err
}

func (j *completionJournal) flush() error {
	if j.err != nil || j.pending.Len() == 0 {
		return j.err
	}
	text := j.pending.String()
	end := 0
	for end < len(text) {
		ch, width := utf8.DecodeRuneInString(text[end:])
		if ch == utf8.RuneError && width == 1 && !utf8.FullRuneInString(text[end:]) {
			break // the rest of this letter is still to come
		}
		end += width
	}
	if end == 0 {
		return nil
	}
	if err := j.admit(func() error { return j.writer.Append(j.field, readableUTF8(text[:end])) }); err != nil {
		return j.remember(err)
	}
	j.pending.Reset()
	j.pending.WriteString(text[end:])
	j.lastFlush = time.Now()
	return nil
}

// readableUTF8 replaces the bytes of a provider that are no text.
func readableUTF8(text string) string { return strings.ToValidUTF8(text, "\uFFFD") }

func (j *completionJournal) capture(field, text string) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.err != nil {
		return false, j.err
	}
	j.reasoningTime.observe(field, text, time.Now())
	if field == "reasoning" {
		j.reasoning = true
	}
	if j.field != field && j.pending.Len() > 0 {
		if err := j.flush(); err != nil {
			return false, err
		}
		if j.pending.Len() > 0 {
			if j.tails == nil {
				j.tails = map[string]string{}
			}
			j.tails[j.field] = j.pending.String()
			j.pending.Reset()
		}
	}
	j.field = field
	if tail := j.tails[field]; tail != "" {
		j.pending.WriteString(tail)
		delete(j.tails, field)
	}
	j.pending.WriteString(text)
	// An explicit empty callback is still an observation. Preserve it once so
	// readers can distinguish an empty stream from one the provider never sent.
	if text == "" && j.pending.Len() == 0 {
		if _, observed := j.writer.Prefix().Fields[field]; !observed {
			if err := j.admit(func() error { return j.writer.Append(field, "") }); err != nil {
				return false, j.remember(err)
			}
		}
	}
	if j.pending.Len() >= 8<<10 || time.Since(j.lastFlush) >= completionFlushInterval {
		if err := j.flush(); err != nil {
			return false, err
		}
	}
	j.scheduleFlush()
	return true, nil
}

func (j *completionJournal) dispatch(value inference.Dispatch) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return fmt.Errorf("completion archive is closed")
	}
	if err := j.flush(); err != nil {
		return err
	}
	// This records an intent immediately before the adapter sends. It does not
	// claim that the provider accepted it or that a model began inference.
	if err := j.admit(func() error { return j.writer.Dispatch(j.attempts+1, value.Transport, value.Data, value.Capacity) }); err != nil {
		return j.remember(err)
	}
	j.attempts++
	j.opaque = j.opaque || value.Transport == "opaque"
	return nil
}

func (j *completionJournal) setMode(mode string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.err != nil {
		return false
	}
	j.mode = mode
	return true
}

func (j *completionJournal) setProgress(progress inference.GenerationProgress) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.err != nil {
		return false, j.err
	}
	j.progress = &progress
	if time.Since(j.lastFlush) >= completionFlushInterval {
		if err := j.flush(); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (j *completionJournal) finish(result inference.Result, completionErr error) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.closed = true
	reasoningMS := j.reasoningTime.finish(time.Now())
	if j.flushTimer != nil {
		j.flushTimer.Stop()
		j.flushTimer = nil
	}
	if err := j.flush(); err == nil {
		if j.pending.Len() > 0 {
			if j.tails == nil {
				j.tails = map[string]string{}
			}
			j.tails[j.field] = j.pending.String()
		}
		for _, field := range slices.Sorted(maps.Keys(j.tails)) { // the stream ended inside a letter
			j.remember(j.admit(func() error { return j.writer.Append(field, readableUTF8(j.tails[field])) }))
		}
	}
	if j.err == nil {
		j.remember(j.admit(func() error { return j.writer.Append("final", result.Text) }))
	}
	if j.err == nil {
		applied := "recorded"
		if j.attempts == 0 {
			applied = "unavailable"
		} else if j.opaque {
			applied = "opaque"
		}
		terminal := struct {
			OutputField         string                        `json:"output_field"`
			ReportedModel       string                        `json:"reported_model,omitempty"`
			FinishReason        string                        `json:"finish_reason"`
			Usage               *inference.CompletionUsage    `json:"usage,omitempty"`
			Capacity            *inference.CallCapacity       `json:"capacity,omitempty"`
			DurationMS          int64                         `json:"duration_ms"`
			Error               string                        `json:"error,omitempty"`
			Dispatches          uint64                        `json:"dispatches"`
			AppliedInput        string                        `json:"applied_input"`
			ReasoningObserved   bool                          `json:"reasoning_observed"`
			ReasoningDurationMS *int64                        `json:"reasoning_duration_ms,omitempty"`
			ProgressMode        string                        `json:"progress_mode,omitempty"`
			LastProgress        *inference.GenerationProgress `json:"last_progress,omitempty"`
			// Built-in engine only: whether and how much prompt state the call
			// reused (live dialog, restored snapshot, or a clean prefill).
			PrefixCache *inference.PrefixCacheTelemetry `json:"prefix_cache,omitempty"`
			// CLI agents only: the native session the call ran in.
			Native *inference.NativeSessionResult `json:"native,omitempty"`
		}{OutputField: "final", ReportedModel: result.ReportedModel,
			FinishReason: result.FinishReason, Usage: result.Usage, Capacity: result.Capacity.Clone(), DurationMS: result.DurationMS,
			Dispatches: j.attempts, AppliedInput: applied, ReasoningObserved: j.reasoning,
			ReasoningDurationMS: reasoningMS,
			ProgressMode:        j.mode, LastProgress: j.progress, PrefixCache: result.PrefixCache, Native: result.Native}
		if completionErr != nil {
			terminal.Error = completionErr.Error()
		}
		raw, err := json.Marshal(terminal)
		if err == nil {
			err = j.admit(func() error { return j.writer.Seal(raw) })
		}
		j.remember(err)
	}
	j.remember(j.writer.Close())
	return j.err
}

// thinking is nil when the thinking had no text yet: then only the page can tell.
func (j *completionJournal) thinking() *CallThinking {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch duration := j.reasoningTime.finish(time.Now()); {
	case duration != nil:
		return &CallThinking{Observed: true, DurationMS: duration}
	case !j.reasoning:
		return &CallThinking{}
	}
	return nil
}

var errArchiveOwnerClosed = errors.New("completion archive owner is closed")

// Close waits only for current filesystem operations. It never waits for an
// inference that ignores cancellation. Its old callbacks cannot write later.
func (s *Service) archiveWrite(write func() error) error {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return errArchiveOwnerClosed
	}
	return write()
}

func (s *Service) archiveFailure(conv *conversation, run *activeTurn, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errArchiveOwnerClosed) {
		return context.Canceled
	}
	conv.mu.Lock()
	if conv.active == run {
		conv.storageError = err.Error()
		run.cause = "storage_error"
		run.cancel()
	}
	conv.mu.Unlock()
	return &Error{Code: "storage", Detail: "record completion: " + err.Error()}
}

func (s *Service) completeArchived(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, request inference.Request) (inference.Result, error) {
	return s.completeArchivedValidated(ctx, conv, run, turn, request, nil)
}

// Validation records the rejected call's terminal outcome without rewriting its
// raw input, draft, reasoning or authoritative result in the diagnostic archive.
func (s *Service) completeArchivedValidated(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, request inference.Request, validate func(inference.Result, error) error) (inference.Result, error) {
	suffix, err := newID()
	if err != nil {
		return inference.Result{}, s.archiveFailure(conv, run, err)
	}
	callID := "call-" + suffix
	input, err := makeCompletionArchiveInput(conv.meta.ID, turn, request)
	if err != nil {
		return inference.Result{}, s.archiveFailure(conv, run, err)
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return inference.Result{}, s.archiveFailure(conv, run, err)
	}
	var writer completionArchiveSink
	err = s.archiveWrite(func() error {
		if s.store.inMemory(conv.meta.ID) {
			// A session kept in memory leaves no call archive on disk either.
			writer = newMemoryCompletionSink(conv.meta.ID, callID)
			return nil
		}
		archived, beginErr := s.archive.Begin(conv.meta.ID, callID, raw)
		writer = archived
		return beginErr
	})
	if err != nil {
		return inference.Result{}, s.archiveFailure(conv, run, err)
	}
	if !s.update(conv, run, func(current *Turn, _ *LiveState) { current.CompletionID = callID }) {
		_ = writer.Close()
		return inference.Result{}, context.Canceled
	}
	// A new call's identity must reach disk before its provider can run, even
	// when the previous tool step was checkpointed less than 100ms ago.
	if err := s.checkpointTurn(conv, run, true); err != nil {
		closeErr := writer.Close()
		if errors.Is(err, context.Canceled) && closeErr == nil {
			return inference.Result{}, err
		}
		return inference.Result{}, s.archiveFailure(conv, run, errors.Join(err, closeErr))
	}
	journal := &completionJournal{writer: writer, admit: s.archiveWrite, lastFlush: time.Now(),
		onError: func(err error) { s.archiveFailure(conv, run, err) }}
	onDelta, onReasoning, onMode, onProgress := request.OnDelta, request.OnReasoning, request.OnMode, request.OnProgress
	request.OnDispatch = func(value inference.Dispatch) error {
		conv.mu.Lock()
		run.fallbackDispatched = true
		conv.mu.Unlock()
		return s.archiveFailure(conv, run, journal.dispatch(value))
	}
	request.OnDelta = func(text string) {
		accepted, err := journal.capture("draft", text)
		s.archiveFailure(conv, run, err)
		if accepted && onDelta != nil {
			onDelta(text)
		}
	}
	request.OnReasoning = func(text string) {
		accepted, err := journal.capture("reasoning", text)
		s.archiveFailure(conv, run, err)
		if accepted && onReasoning != nil {
			onReasoning(text)
		}
	}
	request.OnMode = func(mode string) {
		if journal.setMode(mode) && onMode != nil {
			onMode(mode)
		}
	}
	request.OnProgress = func(progress inference.GenerationProgress) {
		accepted, err := journal.setProgress(progress)
		s.archiveFailure(conv, run, err)
		if accepted && onProgress != nil {
			onProgress(progress)
		}
	}
	result, completionErr := s.complete(ctx, request)
	result.Text = readableUTF8(result.Text)
	if validate != nil {
		completionErr = validate(result, completionErr)
	}
	if err := journal.finish(result, completionErr); err != nil {
		return result, s.archiveFailure(conv, run, err)
	}
	s.archive.thinking.put(conv.meta.ID, callID, journal.thinking())
	return result, completionErr
}
