// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/inference"
)

const contextObservationTimeout = 5 * time.Second
const contextObservationCacheTTL = 30 * time.Second
const contextObservationInputBytes = 16 << 20
const contextObservationArchiveBytes = 64 << 20

type contextObservationKey struct {
	Revision, TurnNumber                               uint64
	TurnID, RequestID, CallID, Provider, Model, Effort string
	CheckpointID, CheckpointSHA                        string
}

// Protected by conversation.mu. Only the latest call's numeric observation is
// cached, never the archived prompt. Concurrent readers share one inspection.
type contextOccupancyObservation struct {
	key       contextObservationKey
	ready     chan struct{}
	until     time.Time
	occupancy *ContextOccupancy
}

func contextObservationKeyLocked(conv *conversation) (contextObservationKey, bool) {
	if conv.active != nil || conv.storageError != "" || conv.revision != conv.durable || conv.meta.Native != nil || len(conv.turns) == 0 {
		return contextObservationKey{}, false
	}
	turn := conv.turns[len(conv.turns)-1]
	if turn.State != "failed" || !ownAgentTurn(turn) || turn.CompletionID == "" || contextOccupancy([]Turn{turn}) != nil {
		return contextObservationKey{}, false
	}
	route := executionRoute(turn)
	if route.Model == "" || !(strings.HasPrefix(route.Provider, "api:") || strings.HasPrefix(route.Provider, "local:") || strings.HasPrefix(route.Provider, "builtin:")) {
		return contextObservationKey{}, false
	}
	key := contextObservationKey{Revision: conv.revision, TurnNumber: turn.Number, TurnID: turn.ID,
		RequestID: turn.RequestID, CallID: turn.CompletionID, Provider: route.Provider, Model: route.Model, Effort: route.Effort}
	if conv.checkpoint != nil {
		key.CheckpointID, key.CheckpointSHA = conv.checkpoint.View.ID, conv.checkpoint.View.SHA256
	}
	// An archived call predating a newly activated checkpoint cannot describe
	// the current working context, even when the latest turn ID is unchanged.
	if contextCheckpointID(turn.Context) != key.CheckpointID || turn.Context != nil && turn.Context.Checkpoint != nil && turn.Context.Checkpoint.SHA256 != key.CheckpointSHA {
		return contextObservationKey{}, false
	}
	return key, true
}

func cloneContextOccupancy(value *ContextOccupancy) *ContextOccupancy {
	if value == nil {
		return nil
	}
	copy := *value
	if value.WindowTokens != nil {
		window := *value.WindowTokens
		copy.WindowTokens = &window
	}
	return &copy
}

// GetContextStatusObserved supplements missing usage from a failed own-agent
// call using the provider's read-only tokenizer. It never generates text,
// restarts a request, or changes a checkpoint. Local readers keep using
// GetContextStatus without any network access.
func (s *Service) GetContextStatusObserved(ctx context.Context, sessionID string) (ContextStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, contextObservationTimeout)
	defer cancel()
	for {
		status, err := s.GetContextStatus(sessionID)
		if err != nil || status.Occupancy != nil {
			return status, err
		}
		inspector, supported := s.deps.Completer.(contextInspector)
		if !supported || ctx.Err() != nil {
			return status, nil
		}
		conv, err := s.lookup(sessionID)
		if err != nil {
			return ContextStatus{}, err
		}
		conv.mu.Lock()
		key, eligible := contextObservationKeyLocked(conv)
		if !eligible {
			conv.mu.Unlock()
			return status, nil
		}
		if status.Active == nil && key.CheckpointID != "" || status.Active != nil && (status.Active.ID != key.CheckpointID || status.Active.SHA256 != key.CheckpointSHA) {
			conv.mu.Unlock()
			continue
		}
		if cached := conv.contextObservation; cached != nil && cached.key == key {
			if cached.ready != nil {
				ready := cached.ready
				conv.mu.Unlock()
				select {
				case <-ctx.Done():
					return status, nil
				case <-ready:
					continue
				}
			}
			if time.Now().Before(cached.until) {
				status.Occupancy = cloneContextOccupancy(cached.occupancy)
				conv.mu.Unlock()
				return status, nil
			}
		}
		observation := &contextOccupancyObservation{key: key, ready: make(chan struct{})}
		conv.contextObservation = observation
		conv.mu.Unlock()

		occupancy, until := s.inspectArchivedContext(ctx, inspector, sessionID, key)
		conv.mu.Lock()
		current, eligible := contextObservationKeyLocked(conv)
		unchanged := eligible && current == key
		if unchanged && ctx.Err() == nil {
			observation.occupancy, observation.until = occupancy, until
		}
		close(observation.ready)
		observation.ready = nil
		conv.mu.Unlock()
		// Re-read local status after I/O; revision/checkpoint changes retire the
		// observation instead of advertising a count for an older prompt.
		if !unchanged {
			return s.GetContextStatus(sessionID)
		}
		status, err = s.GetContextStatus(sessionID)
		if err != nil || status.Occupancy != nil {
			return status, err
		}
		conv.mu.Lock()
		current, eligible = contextObservationKeyLocked(conv)
		if eligible && current == key && ctx.Err() == nil {
			status.Occupancy = cloneContextOccupancy(occupancy)
		}
		conv.mu.Unlock()
		return status, nil
	}
}

func (s *Service) inspectArchivedContext(ctx context.Context, inspector contextInspector, sessionID string, key contextObservationKey) (*ContextOccupancy, time.Time) {
	until := time.Now().Add(contextObservationCacheTTL)
	input, ok := s.readContextObservationInput(ctx, sessionID, key)
	if !ok || ctx.Err() != nil {
		return nil, until
	}
	request := inference.Request{Provider: input.Provider, Model: input.Model, Effort: input.Effort,
		Profile: input.Profile, ManagedTools: input.ManagedTools, CLIIsolation: input.CLIIsolation,
		StructuredOutput: input.StructuredOutput, PrefixCache: input.PrefixCache, System: input.System, Messages: input.Messages}
	inspection, err := inspector.InspectContext(ctx, request)
	now := time.Now()
	fact := inspection.InputTokens
	if err != nil || ctx.Err() != nil || !exactContextObservationFact(fact, now) {
		return nil, until
	}
	occupancy := &ContextOccupancy{Tokens: fact.Tokens, TurnID: key.TurnID,
		Source: "latest_prepared_call:" + fact.Source, ObservedAt: now.UTC()}
	if fact.ValidUntilUnixMS != nil {
		until = earlierObservationExpiry(until, *fact.ValidUntilUnixMS)
	}
	if inspection.Capacity != nil && exactContextObservationFact(inspection.Capacity.ContextWindow, now) {
		window := inspection.Capacity.ContextWindow
		value := window.Tokens
		occupancy.WindowTokens = &value
		if window.ValidUntilUnixMS != nil {
			until = earlierObservationExpiry(until, *window.ValidUntilUnixMS)
		}
	}
	return occupancy, until
}

func exactContextObservationFact(fact *inference.TokenFact, now time.Time) bool {
	return fact != nil && fact.Tokens > 0 && fact.Precision == "reported" && fact.Relation == "exact" &&
		(fact.ObservedAtUnixMS == nil || *fact.ObservedAtUnixMS <= now.UnixMilli()) &&
		(fact.ValidUntilUnixMS == nil || *fact.ValidUntilUnixMS > now.UnixMilli())
}

func earlierObservationExpiry(until time.Time, ms int64) time.Time {
	if value := time.UnixMilli(ms); value.Before(until) {
		return value
	}
	return until
}

// One sequential scan validates the sealed archive and reads its exact input.
// Calling the public 4K-window reader repeatedly here would rescan a long input
// quadratically. Both decoded input and total scan have explicit byte bounds.
func (s *Service) readContextObservationInput(ctx context.Context, sessionID string, key contextObservationKey) (completionArchiveInput, bool) {
	var input completionArchiveInput
	file, err := s.archive.open(sessionID, key.CallID)
	if err != nil {
		return input, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > contextObservationArchiveBytes {
		return input, false
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(file, 0, info.Size()), archiveRecordBytes)
	var text strings.Builder
	fields := map[string]int64{}
	var seq uint64
	var consumed int64
	sealed := false
	for consumed < info.Size() {
		if ctx.Err() != nil {
			return input, false
		}
		record, n, err := archiveLine(reader)
		if err != nil || sealed || record.Seq != seq+1 {
			return input, false
		}
		consumed += n
		seq++
		switch record.Kind {
		case "begin":
			if seq != 1 || record.Schema != archiveSchema || record.SessionID != sessionID || record.CallID != key.CallID {
				return input, false
			}
		case "text":
			if seq == 1 || !archiveFieldName.MatchString(record.Field) || record.Offset != fields[record.Field] {
				return input, false
			}
			fields[record.Field] += int64(utf8.RuneCountInString(record.Text))
			if record.Field == "input" {
				if text.Len()+len(record.Text) > contextObservationInputBytes {
					return input, false
				}
				text.WriteString(record.Text)
			}
		case "seal":
			if _, ok := fields["terminal"]; !ok {
				return input, false
			}
			sealed = true
		default:
			return input, false
		}
	}
	if !sealed || json.Unmarshal([]byte(text.String()), &input) != nil || input.MessagesCapture != "" || input.ContextCapture != "" ||
		input.SessionID != sessionID || input.TurnID != key.TurnID || input.TurnNumber != key.TurnNumber || input.RequestID != key.RequestID ||
		input.Provider != key.Provider || input.Model != key.Model || input.Effort != key.Effort || contextCheckpointID(input.Context) != key.CheckpointID ||
		input.Context != nil && (input.Context.Native != nil || input.Context.Checkpoint != nil && input.Context.Checkpoint.SHA256 != key.CheckpointSHA) {
		return completionArchiveInput{}, false
	}
	return input, true
}
