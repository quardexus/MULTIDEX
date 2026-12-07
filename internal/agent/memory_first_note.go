// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

const memoryFirstNoteSchema = "mdx-memory-first-note/3"
const memoryFirstNoteSelectionSchema = "mdx-memory-first-note-selection/1"

// Unlike the saved-note selector, this decision names an exact candidate or
// explicitly explains which evidence is missing. The provider and host both
// require a nonblank reason; an empty tree is not grounds for deferral.
func parseMemoryFirstNoteSelection(record memoryOperationRecord, output string) (memorySelectionProposal, string, error) {
	var decision struct {
		Schema string `json:"schema"`
		Ref    string `json:"ref"`
		Reason string `json:"reason"`
	}
	if err := decodeStrictMemoryProposal(output, &decision); err != nil {
		return memorySelectionProposal{}, "", err
	}
	if decision.Schema != memoryFirstNoteSelectionSchema || !memoryFirstNoteRequested(record) || !validWorkerText(decision.Reason, 1024, true) {
		return memorySelectionProposal{}, "", &Error{Code: "invalid_memory_proposal", Detail: "first-note selector requires an exact decision and nonempty evidence reason"}
	}
	proposal := memorySelectionProposal{Schema: memorySelectionSchema, State: "need_more_data", Reads: []memorySelectedRead{}, Reason: decision.Reason}
	if decision.Ref == "missing_evidence" {
		return proposal, "", nil
	}
	for _, candidate := range memoryFirstNoteCandidates(record).Candidates {
		if candidate.Ref == decision.Ref {
			proposal.State = "selected"
			return proposal, decision.Ref, nil
		}
	}
	return memorySelectionProposal{}, "", &Error{Code: "invalid_memory_proposal", Detail: "first-note selector cites an unavailable candidate"}
}

// The /3 contract creates one note only in a complete empty store. Its path is
// host-owned, recorded in the worker objective, and never taken from model text.
// ExpectedRevision zero and the store's global revision fence reject a stale
// empty-tree snapshot instead of overwriting a concurrent note.
const memoryFirstNotePath = "facts/first.md"

// A validated selector ref is the complete decision for this narrow first-note
// contract. Project it through the existing proposal validator and durable
// commit path without asking another worker to repeat or rewrite that decision.
// The legacy proposal shape also remains readable for older operation records.
func (s *Service) prepareSelectedFirstMemoryNote(record memoryOperationRecord) (memoryPreparedOperation, error) {
	if record.FirstNoteRef == "" || !memoryFirstNoteRequested(record) {
		return memoryPreparedOperation{}, &Error{Code: "invalid_memory_proposal", Detail: "first-note commit requires a pinned selector decision"}
	}
	raw, err := json.Marshal(struct {
		Schema string              `json:"schema"`
		State  string              `json:"state"`
		Notes  []map[string]string `json:"notes"`
	}{memoryFirstNoteSchema, "complete", []map[string]string{{"ref": record.FirstNoteRef}}})
	if err != nil {
		return memoryPreparedOperation{}, err
	}
	prepared, state, err := s.prepareMemoryCommit(record, nil, string(raw))
	if err != nil {
		return memoryPreparedOperation{}, err
	}
	if state != "complete" {
		return memoryPreparedOperation{}, &Error{Code: "invalid_memory_proposal", Detail: "pinned first-note decision did not prepare one completed note"}
	}
	return prepared, nil
}

type memoryFirstNoteCandidate struct {
	Ref        string `json:"ref"`
	Offset     int64  `json:"offset"`
	NextOffset int64  `json:"next_offset"`
	Text       string `json:"text"`
}

type memoryFirstNotePacket struct {
	Schema       string                     `json:"schema"`
	SourceRef    string                     `json:"source_ref"`
	SourceSHA256 string                     `json:"source_sha256"`
	Offset       int64                      `json:"offset"`
	NextOffset   int64                      `json:"next_offset"`
	Total        int64                      `json:"total"`
	Complete     bool                       `json:"complete"`
	Candidates   []memoryFirstNoteCandidate `json:"candidates"`
}

// Candidates are lexical slices, not host-selected facts. Each clause is
// offered separately and as a cumulative prefix, so punctuation in names or
// abbreviations does not leave only a shortened fact. Selection is the worker's
// decision. Handles are regenerated only from the operation's pinned source.
func memoryFirstNoteCandidates(record memoryOperationRecord) memoryFirstNotePacket {
	packet := memoryFirstNotePacket{Schema: "mdx-memory-first-note-candidates/1", Candidates: []memoryFirstNoteCandidate{}}
	start, end, requested := memoryFirstNoteRange(record)
	if !requested {
		return packet
	}
	source := record.Source
	packet.SourceRef, packet.SourceSHA256 = source.Source.Ref, memoryHash([]byte(source.Text))
	packet.Offset, packet.NextOffset, packet.Total = source.Offset, source.NextOffset, source.Total
	runes := []rune(source.Text)
	if source.NextOffset-source.Offset != int64(len(runes)) || source.NextOffset > source.Total {
		return packet
	}
	packet.Complete = source.NextOffset == source.Total
	first := -1
	appendSpan := func(begin, end int) bool {
		if len(packet.Candidates) == maxMemorySelectedReads {
			packet.Complete = false
			return false
		}
		packet.Candidates = append(packet.Candidates, memoryFirstNoteCandidate{Ref: fmt.Sprintf("c%d", len(packet.Candidates)+1),
			Offset: source.Offset + int64(begin), NextOffset: source.Offset + int64(end), Text: string(runes[begin:end])})
		raw, _ := json.Marshal(packet)
		// Reserve one byte for changing complete:true to complete:false.
		if len(raw) >= maxWorkerMaterialBytes {
			packet.Candidates = packet.Candidates[:len(packet.Candidates)-1]
			packet.Complete = false
			return false
		}
		return true
	}
	appendClause := func(begin, end int) bool {
		for begin < end && unicode.IsSpace(runes[begin]) {
			begin++
		}
		for end > begin && unicode.IsSpace(runes[end-1]) {
			end--
		}
		if begin == end {
			return true
		}
		if first < 0 {
			first = begin
		}
		return appendSpan(begin, end) && (begin == first || appendSpan(first, end))
	}
	var quote rune
	for index := start; index < end; index++ {
		value := runes[index]
		escaped := index > start && runes[index-1] == '\\'
		if quote != 0 {
			if value == quote && !escaped {
				quote = 0
			}
			continue
		}
		if !escaped && (value == '"' || value == '`' || value == '\'' && (index == start || !unicode.IsLetter(runes[index-1]) && !unicode.IsDigit(runes[index-1]))) {
			quote = value
			continue
		}
		boundary := value == '\n' || strings.ContainsRune(".!?", value) &&
			(index+1 < end && unicode.IsSpace(runes[index+1]) || index+1 == end && source.NextOffset == source.Total)
		if boundary {
			if !appendClause(start, index+1) {
				return packet
			}
			start = index + 1
		}
	}
	// Never advertise an unfinished suffix from a truncated history window.
	if start < end && source.NextOffset == source.Total {
		appendClause(start, end)
	}
	return packet
}

func parseMemoryFirstNote(record memoryOperationRecord, output string) (memoryRecordProposal, error) {
	var selection struct {
		Schema string `json:"schema"`
		State  string `json:"state"`
		Notes  []struct {
			Ref string `json:"ref"`
		} `json:"notes"`
	}
	if err := decodeStrictMemoryProposal(output, &selection); err != nil {
		return memoryRecordProposal{}, err
	}
	if selection.Schema != memoryFirstNoteSchema || !memoryFirstNoteRequested(record) {
		return memoryRecordProposal{}, &Error{Code: "invalid_memory_proposal", Detail: "first-note selection schema or bounds differ"}
	}
	// The selector has already established that a complete candidate can
	// satisfy this explicit request. Enforce the same mandatory single write
	// as the provider schema, including for providers that ignore its bounds.
	if selection.State != "complete" || len(selection.Notes) != 1 {
		return memoryRecordProposal{}, &Error{Code: "invalid_memory_proposal", Detail: "explicit first-note request requires exactly one completed note"}
	}
	// This contract selects note sources only; it does not authorize a
	// rewrite of the independently saved dialog cache.
	cache := ""
	if record.View.Base.Dialog != nil {
		cache = record.View.Base.Dialog.Cache.Text
	}
	proposal := memoryRecordProposal{Schema: memoryRecordSchema, State: selection.State, NextCache: &cache, Notes: []memoryRecordNoteProposal{}}
	allowed := map[string]memoryFirstNoteCandidate{}
	for _, candidate := range memoryFirstNoteCandidates(record).Candidates {
		allowed[candidate.Ref] = candidate
	}
	seen := map[string]bool{}
	for _, note := range selection.Notes {
		candidate, ok := allowed[note.Ref]
		if !ok || seen[note.Ref] || record.FirstNoteRef != "" && note.Ref != record.FirstNoteRef {
			return memoryRecordProposal{}, &Error{Code: "invalid_memory_proposal", Detail: "first-note selection cites an unavailable or repeated source span"}
		}
		seen[note.Ref] = true
		proposal.Notes = append(proposal.Notes, memoryRecordNoteProposal{Path: memoryFirstNotePath, Content: candidate.Text})
	}
	return proposal, nil
}
