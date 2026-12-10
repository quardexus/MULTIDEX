// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
	"strings"
)

// instructionInContextStatus marks an instructions.read answered by
// reference: the model's working context still holds the identical document.
const instructionInContextStatus = "already_in_context"

// instructionReadResult returns the topic document, or a short receipt when an
// earlier successful instructions.read of the same document (same version,
// same bytes) is still replayed whole in this conversation's working context.
//
// The decision is deterministic and uses only durable host state: the
// conversation's own turns and the context assembly recorded on the current
// turn, which is what the next request is built from. Subagents run as their
// own conversations, so only their own reads count. A ready-made CLI agent
// keeps its own session and may compact it without the host knowing, so it
// always receives the document, as does a turn whose assembly is unknown.
// MCP reads never come here and always return the document.
func (s *Service) instructionReadResult(conv *conversation, scope CallScope, document json.RawMessage) json.RawMessage {
	conv.mu.Lock()
	turns := append([]Turn(nil), conv.turns...)
	if len(turns) > 1 {
		// A read the agent removed or rewrote in its history is no longer in context.
		prior, _, err := s.workingTurnsLocked(conv, turns[:len(turns)-1])
		if err != nil {
			conv.mu.Unlock()
			return document
		}
		turns = append(prior, turns[len(turns)-1])
	}
	conv.mu.Unlock()
	if receipt, ok := instructionAlreadyInContext(turns, scope.TurnID, document); ok {
		return receipt
	}
	return document
}

func instructionAlreadyInContext(turns []Turn, turnID string, document json.RawMessage) (json.RawMessage, bool) {
	if len(turns) == 0 {
		return nil, false
	}
	current := turns[len(turns)-1]
	if current.ID != turnID || !ownAgentTurn(current) || current.Context == nil {
		return nil, false
	}
	var view *ContextCheckpointView
	switch current.Context.Strategy {
	case "full/1":
	case "checkpoint/1":
		if view = current.Context.Checkpoint; view == nil {
			return nil, false
		}
	default:
		return nil, false
	}
	// A saved receipt holds the document as the tool loop normalized it.
	normalized, err := json.Marshal(document)
	if err != nil {
		return nil, false
	}
	var identity struct {
		Topic   string `json:"topic"`
		Version string `json:"version"`
	}
	if json.Unmarshal(normalized, &identity) != nil || identity.Topic == "" || identity.Version == "" {
		return nil, false
	}
	// The current turn replays every step it has taken so far.
	for index := len(current.Steps) - 1; index >= 0; index-- {
		if step := current.Steps[index]; retainedInstructionCopy(step, identity.Topic, normalized) {
			return instructionInContextReceipt(identity.Topic, identity.Version, current, step), true
		}
	}
	// Prior turns replay exactly the steps the working context assembly does.
	for index := len(turns) - 2; index >= 0; index-- {
		previous := turns[index]
		var coverage []ContextCompactedStep
		if view != nil {
			if !checkpointReplaysTurn(*view, previous) {
				continue
			}
			coverage = view.CompactedSteps
		}
		for position := len(previous.Steps) - 1; position >= 0; position-- {
			step := previous.Steps[position]
			if historicalStepReplayed(previous, step, coverage) && retainedInstructionCopy(step, identity.Topic, normalized) {
				return instructionInContextReceipt(identity.Topic, identity.Version, previous, step), true
			}
		}
	}
	return nil, false
}

// retainedInstructionCopy reports a successful instructions.read whose
// model-facing observation carries exactly this document, untruncated. An
// earlier already_in_context receipt is not a copy of the body.
func retainedInstructionCopy(step ToolStep, topic string, document []byte) bool {
	if projectedInstructionTopic(step) != topic || len(step.Receipt.Result) > instructionObservationBytes || !bytes.Equal(step.Receipt.Result, document) {
		return false
	}
	return strings.Contains(historicalObservation(step), string(document))
}

func instructionInContextReceipt(topic, version string, turn Turn, step ToolStep) json.RawMessage {
	raw, _ := json.Marshal(struct {
		Topic      string `json:"topic"`
		Version    string `json:"version"`
		Status     string `json:"status"`
		ReadAtTurn uint64 `json:"read_at_turn"`
		ResultRef  string `json:"result_ref,omitempty"`
	}{topic, version, instructionInContextStatus, turn.Number, step.ResultRef})
	return raw
}
