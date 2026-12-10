// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const memoryCurrentContextPrefix = "memory-context-sha256:"

// A record cursor tracks background progress, not what "save that" refers to.
// Keep a bounded, pinned neighborhood of user and external-tool evidence even
// when the background worker has already consumed it. Assistant claims and
// memory/control receipts cannot become independent evidence.
func (s *Service) memoryRecordContext(ownerScope CallScope, source *HistoryWindow, includeCurrent bool) ([]HistoryWindow, error) {
	if source == nil || source.Source.Kind != "turn_user" || source.Source.TurnNumber == 0 {
		return nil, nil
	}
	scope := HistoryScope{ThroughTurn: source.Source.TurnNumber - 1}
	candidates, _, err := s.visibleHistoryCandidates(ownerScope.SessionID, scope)
	if err != nil {
		return nil, err
	}
	if includeCurrent && source.Source.TurnID == ownerScope.TurnID {
		current, err := s.memoryCurrentRecordCandidates(ownerScope)
		if err != nil {
			return nil, err
		}
		candidates = append(current, candidates...)
	}
	// Keep failed/uncertain historical outcomes out of the evidence packet and
	// out of result-wrapper resolution. The background cursor policy is separate.
	evidence := candidates[:0]
	for _, candidate := range candidates {
		if candidate.receipt != nil && (!candidate.receipt.OK || candidate.receipt.MayHaveExecuted || candidate.receipt.Error != nil) {
			continue
		}
		evidence = append(evidence, candidate)
	}
	candidates = evidence
	tools := memoryHistoryTools(candidates)
	var windows []HistoryWindow
	for _, candidate := range candidates { // newest first
		if !memoryRecordCandidate(candidate) || !memoryAutomaticHistoryCandidate(candidate, tools) ||
			(candidate.source.Kind != "turn_user" && candidate.source.Kind != "step_receipt") {
			continue
		}
		var window HistoryWindow
		if candidate.source.TurnID == ownerScope.TurnID {
			window, err = memoryCurrentContextWindow(ownerScope, source.Scope, candidate)
		} else {
			window, err = s.readVisibleHistory(ownerScope.SessionID, scope, candidate.source.Ref, 0, 2048)
		}
		if err != nil {
			return nil, err
		}
		if window.NextOffset == window.Offset {
			continue
		}
		next := append([]HistoryWindow{window}, windows...)
		if len(memoryRecordContextPacket(next)) > maxWorkerMaterialBytes {
			break
		}
		windows = next
		if len(windows) == 8 {
			break
		}
	}
	return windows, nil
}

// This is a private admission snapshot, not an active-turn history endpoint.
// Copy text while holding the conversation lock; later receipts, question
// answers and turn revisions cannot change the worker's admitted evidence.
// startMemoryOperation has already recovered the selected owner before taking
// its admission/write/memory locks; do not recursively run recovery here.
func (s *Service) memoryCurrentRecordCandidates(scope CallScope) ([]historyCandidate, error) {
	parent, err := s.lookup(scope.SessionID)
	if err != nil {
		return nil, err
	}
	s.load(parent)
	parent.mu.Lock()
	defer parent.mu.Unlock()
	owner, ready := memoryOwnerReadyLocked(parent, scope, "record")
	if !ready || scope.Mode != parent.meta.Mode || owner.Revision == 0 || owner.Revision > parent.durable {
		return nil, &Error{Code: "conflict", Detail: "memory context owner is not the active durable record step"}
	}
	boundary := -1
	for i, step := range owner.Steps {
		if step.ID == scope.StepID && step.Request != nil && step.Request.Name == "memory.record" && step.Revision > 0 {
			boundary = i
			break
		}
	}
	if boundary < 0 {
		return nil, &Error{Code: "conflict", Detail: "memory context record boundary is unavailable"}
	}
	before := owner.Steps[boundary]
	base := historyRef{Version: historyRefVersion, Session: scope.SessionID, TurnID: owner.ID, Turn: owner.Number, TurnRevision: owner.Revision}
	var candidates []historyCandidate
	for index := 0; index <= boundary; index++ {
		for _, input := range collectTurnInputs(owner, runInputMark{}, &index, true, true) {
			if input.steering != nil {
				user := input.steering
				if user.TextTruncated || !legacyIDPattern.MatchString(user.RequestID) || user.AcceptedAt.IsZero() || user.AcceptedAt.After(before.StartedAt) {
					continue
				}
				appendHistoryDirect(&candidates, base, "turn_user", "steering:"+user.RequestID+":text", user.Text, owner.State, nil)
			} else if question := input.question; question != nil && question.SessionID == scope.SessionID && question.Revision <= before.Revision &&
				validateTurnQuestions(Turn{ID: owner.ID, Revision: owner.Revision, Steps: owner.Steps, Questions: []QuestionRecord{*question}}) == nil {
				appendHistoryDirect(&candidates, base, "turn_user", "question:"+question.QuestionID+":dialog", questionContextMessage(*question).Content, owner.State, nil)
			}
		}
		if index == boundary {
			break
		}
		step := owner.Steps[index]
		if step.State != "completed" || step.Revision == 0 || step.Revision > before.Revision || step.Revision > parent.durable || step.Request == nil ||
			step.Receipt == nil || !step.Receipt.OK || step.Receipt.Error != nil || step.Receipt.MayHaveExecuted || step.ResultTruncated {
			continue
		}
		raw, err := json.Marshal(step.Receipt)
		if err != nil {
			return nil, &Error{Code: "storage", Detail: "encode memory context receipt: " + err.Error()}
		}
		appendHistoryDirect(&candidates, base, "step_receipt", "step:"+step.ID+":receipt", string(raw), owner.State, &step)
		candidates[len(candidates)-1].request = &ToolRequest{Name: step.Request.Name, Args: append(json.RawMessage(nil), step.Request.Args...)}
	}
	for i, j := 0, len(candidates)-1; i < j; i, j = i+1, j-1 {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	}
	return candidates, nil
}

func memoryCurrentContextRef(scope CallScope, window HistoryWindow) string {
	window.Source.Ref = ""
	textHash := memoryHash([]byte(window.Text))
	window.Text = ""
	raw, _ := json.Marshal(struct {
		Version int           `json:"version"`
		Owner   CallScope     `json:"owner"`
		Window  HistoryWindow `json:"window"`
		SHA256  string        `json:"text_sha256"`
	}{1, scope, window, textHash})
	return memoryCurrentContextPrefix + memoryHash(raw)
}

func memoryCurrentContextWindow(owner CallScope, scope HistoryScope, candidate historyCandidate) (HistoryWindow, error) {
	text, total, err := directHistoryWindow(candidate.text, 0, 2048)
	if err != nil {
		return HistoryWindow{}, err
	}
	window := HistoryWindow{Scope: scope, Source: candidate.source, Text: text, NextOffset: int64(utf8.RuneCountInString(text)), Total: total}
	window.Source.Ref = memoryCurrentContextRef(owner, window)
	window, err = fitHistoryWindow(window)
	window.Source.Ref = memoryCurrentContextRef(owner, window)
	return window, err
}

func validateMemoryRecordContext(record memoryOperationRecord) error {
	if len(record.Context) > 8 || len(memoryRecordContextPacket(record.Context)) > maxWorkerMaterialBytes {
		return fmt.Errorf("memory record context exceeds its bound")
	}
	for _, window := range record.Context {
		source := window.Source
		if record.Source == nil || record.View.Kind != "record" || source.Ref == "" || !source.Sealed || source.Completeness != "exact" ||
			(source.Kind != "turn_user" && source.Kind != "step_receipt") || !utf8.ValidString(window.Text) || window.Offset < 0 || window.NextOffset > window.Total ||
			window.NextOffset <= window.Offset || window.NextOffset-window.Offset > 2048 || window.NextOffset-window.Offset != int64(utf8.RuneCountInString(window.Text)) {
			return fmt.Errorf("memory record context differs from its bounded history")
		}
		if strings.HasPrefix(source.Ref, memoryCurrentContextPrefix) {
			scope := CallScope{SessionID: record.View.SessionID, TurnID: record.View.ParentTurnID, StepID: record.View.ParentStepID, Mode: record.View.Mode}
			userField := source.Kind == "turn_user" && source.StepID == "" && (strings.HasPrefix(source.Field, "question:") && strings.HasSuffix(source.Field, ":dialog") ||
				strings.HasPrefix(source.Field, "steering:") && strings.HasSuffix(source.Field, ":text"))
			receiptField := source.Kind == "step_receipt" && source.StepID != "" && source.StepID != scope.StepID && source.Field == "step:"+source.StepID+":receipt"
			if record.View.Trigger != memoryOperationExplicit || source.TurnID != scope.TurnID || record.Source.Source.TurnID != scope.TurnID ||
				source.TurnNumber != record.Source.Source.TurnNumber || source.TurnRevision == 0 || source.CallID != "" || window.Scope != record.Scope ||
				(!userField && !receiptField) || source.Ref != memoryCurrentContextRef(scope, window) {
				return fmt.Errorf("memory current context differs from its host-pinned snapshot")
			}
			continue
		}
		// Existing terminal-history windows retain their original reference and
		// scope across restart. Validate the pin without reopening active history.
		ref, err := decodeHistoryRef(source.Ref)
		if err != nil || source.TurnNumber >= record.Source.Source.TurnNumber || ref.encoded() != source.Ref || ref.Session != record.View.SessionID ||
			ref.Through != window.Scope.ThroughTurn || ref.Kind != source.Kind || ref.TurnID != source.TurnID || ref.Turn != source.TurnNumber ||
			ref.TurnRevision != source.TurnRevision || ref.StepID != source.StepID || ref.Call != source.CallID || ref.Call != "" || ref.Field != source.Field {
			return fmt.Errorf("memory record context differs from its pinned history reference")
		}
	}
	return nil
}

func memoryRecordContextPacket(windows []HistoryWindow) string {
	raw, _ := json.Marshal(struct {
		Schema  string          `json:"schema"`
		Windows []HistoryWindow `json:"windows"`
	}{"mdx-memory-record-context/1", windows})
	return string(raw)
}

func memoryRecordHasVerbatimEvidence(record memoryOperationRecord, text string) bool {
	text = strings.TrimSpace(text)
	if record.Source != nil && strings.Contains(record.Source.Text, text) {
		return true
	}
	for _, window := range record.Context {
		if strings.Contains(window.Text, text) {
			return true
		}
	}
	return false
}
