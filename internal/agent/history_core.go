// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf8"
)

const historyReplyBytes = 6 << 10
const historyScanBytes = 1 << 20
const historyRefVersion = 1

type historyRef struct {
	Version      int    `json:"v"`
	Session      string `json:"s"`
	Through      uint64 `json:"h"`
	Kind         string `json:"k"`
	Turn         uint64 `json:"n"`
	TurnID       string `json:"t"`
	TurnRevision uint64 `json:"r"`
	StepID       string `json:"i,omitempty"`
	StepRevision uint64 `json:"j,omitempty"`
	Call         string `json:"c,omitempty"`
	Field        string `json:"f,omitempty"`
	Seq          uint64 `json:"q,omitempty"`
	Bytes        int64  `json:"b,omitempty"`
}

func (r historyRef) encoded() string {
	raw, _ := json.Marshal(r)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeHistoryRef(value string) (historyRef, error) {
	var ref historyRef
	if len(value) == 0 || len(value) > 8192 {
		return ref, fmt.Errorf("invalid history reference")
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) > historyReplyBytes || json.Unmarshal(raw, &ref) != nil || ref.Version != historyRefVersion ||
		!sessionName.MatchString(ref.Session) || ref.Through == 0 || ref.Turn == 0 || ref.Turn > ref.Through || ref.TurnID == "" || ref.TurnRevision == 0 {
		return historyRef{}, fmt.Errorf("invalid history reference")
	}
	if ref.Kind == "" || ref.Field == "" || ref.Call == "" && (ref.Seq != 0 || ref.Bytes != 0) ||
		ref.Call != "" && (!archiveCallName.MatchString(ref.Call) || !archiveFieldName.MatchString(ref.Field) || ref.Seq == 0 || ref.Bytes <= 0) {
		return historyRef{}, fmt.Errorf("invalid history archive reference")
	}
	return ref, nil
}

type historyCandidate struct {
	ref          historyRef
	source       HistorySource
	text         string
	receipt      *ToolReceipt
	request      *ToolRequest
	archive      bool
	completeness string
}

func directCompleteness(kind, state string) string {
	if kind == "turn_draft" || kind == "turn_pending_reply" || kind == "turn_output" && state != "completed" {
		return "partial"
	}
	return "exact"
}

func appendHistoryDirect(out *[]historyCandidate, base historyRef, kind, field, text, state string, step *ToolStep) {
	if text == "" {
		return
	}
	base.Kind, base.Field = kind, field
	if step != nil {
		base.StepID, base.StepRevision = step.ID, step.Revision
	}
	completeness := directCompleteness(kind, state)
	source := HistorySource{Kind: kind, TurnID: base.TurnID, TurnNumber: base.Turn, TurnRevision: base.TurnRevision,
		StepID: base.StepID, Field: field, Sealed: true, Completeness: completeness}
	source.Ref = base.encoded()
	*out = append(*out, historyCandidate{ref: base, source: source, text: text, completeness: completeness})
}

func appendHistoryCall(out *[]historyCandidate, base historyRef, call string, step *ToolStep) {
	if call == "" {
		return
	}
	if step != nil {
		base.StepID, base.StepRevision = step.ID, step.Revision
	}
	for _, field := range []string{"terminal", "final", "reasoning"} {
		kind := "call_" + field
		ref := base
		ref.Kind, ref.Call, ref.Field = kind, call, field
		source := HistorySource{Kind: kind, TurnID: base.TurnID, TurnNumber: base.Turn, TurnRevision: base.TurnRevision,
			StepID: ref.StepID, CallID: call, Field: field}
		*out = append(*out, historyCandidate{ref: ref, source: source, archive: true})
	}
}

func appendHistoryReceipt(out *[]historyCandidate, base historyRef, state string, step *ToolStep) {
	if step == nil || step.Receipt == nil {
		return
	}
	base.Kind, base.Field, base.StepID, base.StepRevision = "step_receipt", "step:"+step.ID+":receipt", step.ID, step.Revision
	source := HistorySource{Kind: base.Kind, TurnID: base.TurnID, TurnNumber: base.Turn, TurnRevision: base.TurnRevision,
		StepID: step.ID, Field: base.Field, Sealed: true, Completeness: directCompleteness(base.Kind, state)}
	source.Ref = base.encoded()
	*out = append(*out, historyCandidate{ref: base, source: source, receipt: step.Receipt, request: step.Request, completeness: source.Completeness})
}

func (candidate historyCandidate) directText() (string, error) {
	if candidate.receipt == nil {
		return candidate.text, nil
	}
	raw, err := json.Marshal(candidate.receipt)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// visibleHistoryCandidates leaves out sources that copy a record the model's
// working history removed. Operator reads and stored-proof checks stay raw.
func (s *Service) visibleHistoryCandidates(id string, scope HistoryScope) ([]historyCandidate, string, error) {
	return s.historyCandidatesView(id, scope, true)
}

func (s *Service) historyCandidatesView(id string, scope HistoryScope, visible bool) ([]historyCandidate, string, error) {
	return s.historyCandidatesOf(id, scope, 0, visible)
}

// historyCandidatesOf lists the sources of one turn, or of the whole scope when
// only is zero.
func (s *Service) historyCandidatesOf(id string, scope HistoryScope, only uint64, visible bool) ([]historyCandidate, string, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return nil, "", err
	}
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.storageError != "" {
		return nil, "", &Error{Code: "storage", Detail: conv.storageError}
	}
	if conv.legacy != nil || scope.ThroughTurn > uint64(len(conv.turns)) {
		return nil, "", &Error{Code: "invalid", Detail: "history scope is unavailable"}
	}
	if scope.ThroughTurn == 0 {
		empty := sha256.Sum256(nil)
		return []historyCandidate{}, hex.EncodeToString(empty[:]), nil
	}
	for i := uint64(0); i < scope.ThroughTurn; i++ {
		turn := conv.turns[i]
		if turn.Number != i+1 || turn.State == "running" || turn.Revision == 0 || turn.Revision > conv.durable {
			return nil, "", &Error{Code: "storage", Detail: "history scope contains a nonterminal or undurable turn"}
		}
	}
	out := []historyCandidate{}
	for number := scope.ThroughTurn; number > 0; number-- {
		if only != 0 && number != only {
			continue
		}
		turn := conv.turns[number-1]
		base := historyRef{Version: historyRefVersion, Session: id, Through: scope.ThroughTurn, Turn: turn.Number, TurnID: turn.ID, TurnRevision: turn.Revision}
		appendHistoryDirect(&out, base, "turn_output", "output", turn.Output, turn.State, nil)
		appendHistoryDirect(&out, base, "turn_pending_reply", "pending_reply", turn.PendingReply, turn.State, nil)
		appendHistoryDirect(&out, base, "turn_draft", "draft", turn.Draft, turn.State, nil)
		appendHistoryCall(&out, base, turn.CompletionID, nil)
		for index := len(turn.Steps) - 1; index >= 0; index-- {
			step := turn.Steps[index]
			appendHistoryReceipt(&out, base, turn.State, &step)
			if text, textErr := turnText(turn, "step:"+step.ID+":intent"); textErr == nil {
				appendHistoryDirect(&out, base, "step_intent", "step:"+step.ID+":intent", text, turn.State, &step)
			}
			appendHistoryDirect(&out, base, "step_reply", "step:"+step.ID+":reply", step.Reply, turn.State, &step)
			appendHistoryCall(&out, base, step.CompletionID, &step)
		}
		appendHistoryDirect(&out, base, "turn_user", "text", turn.Text, turn.State, nil)
		for _, input := range turn.Steering {
			appendHistoryDirect(&out, base, "turn_output", "steering:"+input.RequestID+":previous_output", input.PreviousOutput, "completed", nil)
			appendHistoryCall(&out, base, input.PreviousCompletionID, nil)
			appendHistoryDirect(&out, base, "turn_user", "steering:"+input.RequestID+":text", input.Text, turn.State, nil)
		}
		for _, question := range turn.Questions {
			appendHistoryDirect(&out, base, "turn_user", "question:"+question.QuestionID+":dialog", questionContextMessage(question).Content, turn.State, nil)
		}
	}
	if visible {
		if out, err = s.filterVisibleHistory(conv, conv.turns[:scope.ThroughTurn], out); err != nil {
			return nil, "", err
		}
	}
	hash := sha256.New()
	for _, candidate := range out {
		pin := candidate.ref
		pin.Seq, pin.Bytes = 0, 0
		raw, _ := json.Marshal(pin)
		hash.Write(raw)
	}
	return out, hex.EncodeToString(hash.Sum(nil)), nil
}

func historyError(err error) error {
	if err == nil {
		return nil
	}
	var pathError *os.PathError
	if os.IsNotExist(err) {
		return &Error{Code: "not_found", Detail: err.Error()}
	}
	if errors.As(err, &pathError) {
		return &Error{Code: "storage", Detail: err.Error()}
	}
	return &Error{Code: "invalid", Detail: err.Error()}
}

func (s *Service) hydrateHistoryArchive(candidate historyCandidate, pinned string) (historyCandidate, ArchivePrefix, bool, error) {
	var prefix ArchivePrefix
	var err error
	if pinned == "" {
		prefix, err = s.archive.Recover(candidate.ref.Session, candidate.ref.Call)
	} else {
		ref, decodeErr := decodeHistoryRef(pinned)
		if decodeErr != nil || ref.Session != candidate.ref.Session || ref.Through != candidate.ref.Through || ref.Kind != candidate.ref.Kind ||
			ref.Turn != candidate.ref.Turn || ref.TurnID != candidate.ref.TurnID || ref.TurnRevision != candidate.ref.TurnRevision ||
			ref.StepID != candidate.ref.StepID || ref.StepRevision != candidate.ref.StepRevision || ref.Call != candidate.ref.Call || ref.Field != candidate.ref.Field {
			return candidate, prefix, false, &Error{Code: "invalid", Detail: "history reference differs from pinned source"}
		}
		prefix, err = s.archive.RecoverPrefix(ref.Session, ref.Call, ref.Seq, ref.Bytes)
	}
	if err != nil {
		if pinned == "" && !os.IsNotExist(err) {
			return candidate, prefix, false, &Error{Code: "storage", Detail: err.Error()}
		}
		return candidate, prefix, false, historyError(err)
	}
	if prefix.Seq == 0 || prefix.Bytes <= 0 {
		return candidate, prefix, false, &Error{Code: "storage", Detail: "linked completion archive has no readable prefix"}
	}
	if _, ok := prefix.Fields[candidate.ref.Field]; !ok {
		if pinned != "" {
			return candidate, prefix, false, &Error{Code: "invalid", Detail: "pinned history field is unavailable"}
		}
		return candidate, prefix, false, nil
	}
	candidate.ref.Seq, candidate.ref.Bytes = prefix.Seq, prefix.Bytes
	candidate.completeness = "partial"
	if prefix.Sealed && !prefix.UnknownTail {
		candidate.completeness = "exact"
	}
	candidate.source.Ref = candidate.ref.encoded()
	candidate.source.Sealed = prefix.Sealed
	candidate.source.Completeness = candidate.completeness
	if pinned != "" && candidate.source.Ref != pinned {
		return candidate, prefix, false, &Error{Code: "invalid", Detail: "history archive prefix changed"}
	}
	return candidate, prefix, true, nil
}

func findHistoryCandidate(candidates []historyCandidate, ref historyRef) (historyCandidate, bool) {
	for _, candidate := range candidates {
		pin := candidate.ref
		if pin.Kind == ref.Kind && pin.Turn == ref.Turn && pin.TurnID == ref.TurnID && pin.TurnRevision == ref.TurnRevision &&
			pin.StepID == ref.StepID && pin.StepRevision == ref.StepRevision && pin.Call == ref.Call && pin.Field == ref.Field {
			return candidate, true
		}
	}
	return historyCandidate{}, false
}

func fitHistoryWindow(window HistoryWindow) (HistoryWindow, error) {
	for {
		window.NextOffset = window.Offset + int64(utf8.RuneCountInString(window.Text))
		raw, err := json.Marshal(window)
		if err != nil {
			return window, err
		}
		if len(raw) <= historyReplyBytes {
			return window, nil
		}
		chars := []rune(window.Text)
		if len(chars) == 0 {
			return window, fmt.Errorf("history metadata exceeds response budget")
		}
		window.Text = string(chars[:len(chars)*3/4])
	}
}

func directHistoryWindow(text string, offset int64, limit int) (string, int64, error) {
	total := int64(utf8.RuneCountInString(text))
	if offset < 0 || offset > total {
		return "", total, fmt.Errorf("history offset exceeds source")
	}
	chars := make([]rune, 0, limit)
	var at int64
	for _, ch := range text {
		if at >= offset && len(chars) < limit {
			chars = append(chars, ch)
		}
		at++
		if len(chars) == limit {
			break
		}
	}
	return string(chars), total, nil
}

// ReadHistory reads one source selected by an opaque search result reference.
// A reference names the scope it was made in and stays readable in later turns.
// Offsets are Unicode code points; the returned JSON representation is bounded.
func (s *Service) ReadHistory(id string, scope HistoryScope, value string, offset int64, limit int) (HistoryWindow, error) {
	return s.readHistoryView(id, scope, value, offset, limit, false)
}

// readVisibleHistory is ReadHistory as the model may see it.
func (s *Service) readVisibleHistory(id string, scope HistoryScope, value string, offset int64, limit int) (HistoryWindow, error) {
	return s.readHistoryView(id, scope, value, offset, limit, true)
}

func (s *Service) readHistoryView(id string, scope HistoryScope, value string, offset int64, limit int, visible bool) (HistoryWindow, error) {
	out := HistoryWindow{Scope: scope, Offset: offset, NextOffset: offset}
	if offset < 0 || limit < 0 || limit > 4096 {
		return out, &Error{Code: "invalid", Detail: "invalid history window"}
	}
	if limit == 0 {
		limit = 2048
	}
	ref, err := decodeHistoryRef(value)
	if err != nil || ref.Session != id || ref.Through > scope.ThroughTurn {
		return out, &Error{Code: "invalid", Detail: "history reference differs from requested scope"}
	}
	scope.ThroughTurn = ref.Through
	out.Scope = scope
	candidates, _, err := s.historyCandidatesOf(id, scope, ref.Turn, visible)
	if err != nil {
		return out, err
	}
	candidate, ok := findHistoryCandidate(candidates, ref)
	if !ok {
		return out, &Error{Code: "invalid", Detail: "history source is outside the pinned scope"}
	}
	if candidate.archive {
		candidate, prefix, present, hydrateErr := s.hydrateHistoryArchive(candidate, value)
		if hydrateErr != nil {
			return out, hydrateErr
		}
		if !present || offset > prefix.Fields[candidate.ref.Field] {
			return out, &Error{Code: "invalid", Detail: "history archive field or offset is unavailable"}
		}
		window, readErr := s.archive.Read(prefix, candidate.ref.Field, offset, limit)
		if readErr != nil {
			return out, &Error{Code: "storage", Detail: readErr.Error()}
		}
		out.Source, out.Text, out.Total = candidate.source, window.Text, window.Total
	} else {
		if candidate.source.Ref != value {
			return out, &Error{Code: "invalid", Detail: "history reference changed"}
		}
		sourceText, textErr := candidate.directText()
		if textErr != nil {
			return out, &Error{Code: "storage", Detail: "encode durable history source: " + textErr.Error()}
		}
		text, total, readErr := directHistoryWindow(sourceText, offset, limit)
		if readErr != nil {
			return out, &Error{Code: "invalid", Detail: readErr.Error()}
		}
		out.Source, out.Text, out.Total = candidate.source, text, total
	}
	out, err = fitHistoryWindow(out)
	if err != nil {
		return out, &Error{Code: "invalid", Detail: err.Error()}
	}
	return out, nil
}

type historyCursor struct {
	Version int    `json:"v"`
	Session string `json:"s"`
	Through uint64 `json:"h"`
	Query   string `json:"q"`
	Plan    string `json:"p"`
	Index   int    `json:"i"`
	Ref     string `json:"r,omitempty"`
	ByteAt  int    `json:"b,omitempty"`
	RuneAt  int64  `json:"u,omitempty"`
	Archive string `json:"a,omitempty"`
}

func (c historyCursor) encoded() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeHistoryCursor(value string) (historyCursor, error) {
	var cursor historyCursor
	if len(value) == 0 || len(value) > 8192 {
		return cursor, fmt.Errorf("invalid history cursor")
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) > historyReplyBytes || json.Unmarshal(raw, &cursor) != nil || cursor.Version != historyRefVersion ||
		!sessionName.MatchString(cursor.Session) || cursor.Through == 0 || cursor.Index < 0 || cursor.ByteAt < 0 || cursor.RuneAt < 0 {
		return historyCursor{}, fmt.Errorf("invalid history cursor")
	}
	return cursor, nil
}

func fitHistorySearch(out HistorySearch) bool {
	raw, err := json.Marshal(out)
	return err == nil && len(raw) <= historyReplyBytes
}

func finishHistorySearch(out HistorySearch, cursor historyCursor, complete bool) (HistorySearch, error) {
	out.Complete = complete
	if !complete {
		out.NextCursor = cursor.encoded()
	}
	if !fitHistorySearch(out) {
		return out, &Error{Code: "invalid", Detail: "history search response exceeds budget"}
	}
	return out, nil
}

// SearchHistory searches immutable prior history literally in newest-source
// order. It never executes a provider/tool call or rewrites saved history.
func (s *Service) SearchHistory(id string, scope HistoryScope, query, cursorValue string, limit int) (HistorySearch, error) {
	return s.searchHistoryView(id, scope, query, cursorValue, limit, false)
}

// searchVisibleHistory is SearchHistory as the model may see it.
func (s *Service) searchVisibleHistory(id string, scope HistoryScope, query, cursorValue string, limit int) (HistorySearch, error) {
	return s.searchHistoryView(id, scope, query, cursorValue, limit, true)
}

func (s *Service) searchHistoryView(id string, scope HistoryScope, query, cursorValue string, limit int, visible bool) (HistorySearch, error) {
	out := HistorySearch{Scope: scope, Matches: []HistoryMatch{}}
	needleRunes := utf8.RuneCountInString(query)
	if !utf8.ValidString(query) || needleRunes < 1 || needleRunes > 64 || len(cursorValue) > 8192 || limit < 0 || limit > 20 {
		return out, &Error{Code: "invalid", Detail: "invalid history search"}
	}
	if limit == 0 {
		limit = 10
	}
	candidates, plan, err := s.historyCandidatesView(id, scope, visible)
	if err != nil {
		return out, err
	}
	cursor := historyCursor{Version: historyRefVersion, Session: id, Through: scope.ThroughTurn, Query: query, Plan: plan}
	if cursorValue != "" {
		cursor, err = decodeHistoryCursor(cursorValue)
		if err != nil || cursor.Session != id || cursor.Through != scope.ThroughTurn || cursor.Query != query || cursor.Plan != plan || cursor.Index > len(candidates) {
			return out, &Error{Code: "invalid", Detail: "history cursor differs from requested scope"}
		}
	}
	passOver := func(call string) {
		if !slices.Contains(out.Unreadable, call) && len(out.Unreadable) < 8 {
			out.Unreadable = append(out.Unreadable, call)
		}
		cursor.Index++
		cursor.Ref, cursor.Archive = "", ""
	}
	for cursor.Index < len(candidates) && out.ScannedBytes < historyScanBytes && len(out.Matches) < limit {
		candidate := candidates[cursor.Index]
		if candidate.archive {
			candidate, prefix, present, hydrateErr := s.hydrateHistoryArchive(candidate, cursor.Ref)
			if hydrateErr != nil && cursorValue != "" && cursor.Ref != "" && errorCode(hydrateErr) == "invalid" {
				return out, hydrateErr // the cursor does not fit its source
			}
			if hydrateErr != nil {
				passOver(candidate.ref.Call)
				continue
			}
			if !present {
				cursor.Index++
				cursor.Ref, cursor.Archive = "", ""
				continue
			}
			if cursor.Ref == "" {
				cursor.Ref = candidate.source.Ref
			} else if cursor.Ref != candidate.source.Ref {
				return out, &Error{Code: "invalid", Detail: "history cursor source changed"}
			}
			remaining := historyScanBytes - int(out.ScannedBytes)
			if remaining < 2*archiveRecordBytes {
				return finishHistorySearch(out, cursor, false)
			}
			before := cursor
			found, searchErr := s.archive.Search(prefix, candidate.ref.Field, query, cursor.Archive, 1, remaining)
			if searchErr != nil && cursor.Archive == "" {
				passOver(candidate.ref.Call)
				continue
			}
			if searchErr != nil {
				return out, historyError(searchErr)
			}
			out.ScannedBytes += found.ScannedBytes
			cursor.Archive = found.NextCursor
			if found.Complete {
				cursor.Index++
				cursor.Ref, cursor.Archive = "", ""
			}
			if len(found.Matches) > 0 {
				match := found.Matches[0]
				trial := out
				trial.Matches = append(append([]HistoryMatch(nil), out.Matches...), HistoryMatch{Source: candidate.source, Offset: match.Offset, End: match.End, Excerpt: match.Excerpt})
				trialCursor := cursor
				trial.NextCursor = trialCursor.encoded()
				if !fitHistorySearch(trial) {
					cursor = before
					out.ScannedBytes -= found.ScannedBytes
					return finishHistorySearch(out, cursor, false)
				}
				out.Matches = trial.Matches
			}
			continue
		}
		if cursor.Ref == "" {
			cursor.Ref = candidate.source.Ref
		} else if cursor.Ref != candidate.source.Ref || cursor.Archive != "" {
			return out, &Error{Code: "invalid", Detail: "history cursor source changed"}
		}
		sourceText, textErr := candidate.directText()
		if textErr != nil {
			return out, &Error{Code: "storage", Detail: "encode durable history source: " + textErr.Error()}
		}
		if cursor.ByteAt > len(sourceText) || cursor.ByteAt < len(sourceText) && !utf8.RuneStart(sourceText[cursor.ByteAt]) ||
			int64(utf8.RuneCountInString(sourceText[:cursor.ByteAt])) != cursor.RuneAt {
			return out, &Error{Code: "invalid", Detail: "history cursor offset changed"}
		}
		for cursor.ByteAt < len(sourceText) && out.ScannedBytes < historyScanBytes && len(out.Matches) < limit {
			beforeByte, beforeRune := cursor.ByteAt, cursor.RuneAt
			_, width := utf8.DecodeRuneInString(sourceText[cursor.ByteAt:])
			if width <= 0 {
				return out, &Error{Code: "storage", Detail: "durable history source is not valid UTF-8"}
			}
			if out.ScannedBytes+int64(width) > historyScanBytes {
				// The cursor stays at this rune. A fresh page gets a fresh byte
				// budget and can consume it; do not spin in the outer source loop.
				return finishHistorySearch(out, cursor, false)
			}
			matched := strings.HasPrefix(sourceText[cursor.ByteAt:], query)
			cursor.ByteAt += width
			cursor.RuneAt++
			out.ScannedBytes += int64(width)
			if matched {
				trial := out
				trial.Matches = append(append([]HistoryMatch(nil), out.Matches...), HistoryMatch{Source: candidate.source,
					Offset: beforeRune, End: beforeRune + int64(needleRunes), Excerpt: query})
				trial.NextCursor = cursor.encoded()
				if !fitHistorySearch(trial) {
					cursor.ByteAt, cursor.RuneAt = beforeByte, beforeRune
					out.ScannedBytes -= int64(width)
					return finishHistorySearch(out, cursor, false)
				}
				out.Matches = trial.Matches
			}
		}
		if cursor.ByteAt == len(sourceText) {
			cursor.Index++
			cursor.Ref, cursor.ByteAt, cursor.RuneAt = "", 0, 0
		}
	}
	return finishHistorySearch(out, cursor, cursor.Index == len(candidates))
}
