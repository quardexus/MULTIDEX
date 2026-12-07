// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

func decodeStrictMemoryProposal(raw string, out any) error {
	if !utf8.ValidString(raw) || len(raw) == 0 || len(raw) > maxWorkerMaterialBytes {
		return &Error{Code: "invalid_memory_proposal", Detail: "memory proposal is empty, invalid or too large"}
	}
	unique := json.NewDecoder(strings.NewReader(raw))
	if _, err := uniqueValue(unique, 0); err != nil {
		return &Error{Code: "invalid_memory_proposal", Detail: err.Error()}
	}
	if _, err := unique.Token(); err != io.EOF {
		return &Error{Code: "invalid_memory_proposal", Detail: "memory proposal has trailing data"}
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return &Error{Code: "invalid_memory_proposal", Detail: err.Error()}
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return &Error{Code: "invalid_memory_proposal", Detail: "memory proposal has trailing data"}
	}
	return nil
}

func parseMemorySelection(raw string, allowed map[string]MemoryNoteSource) (memorySelectionProposal, error) {
	var proposal memorySelectionProposal
	if err := decodeStrictMemoryProposal(raw, &proposal); err != nil {
		return proposal, err
	}
	if proposal.Schema != memorySelectionSchema || (proposal.State != "selected" && proposal.State != "need_more_data") || proposal.Reads == nil ||
		len(proposal.Reads) > maxMemorySelectedReads || !validWorkerText(proposal.Reason, 1024, false) {
		return proposal, &Error{Code: "invalid_memory_proposal", Detail: "memory selection schema or bounds differ"}
	}
	if proposal.State == "need_more_data" && len(proposal.Reads) != 0 {
		return proposal, &Error{Code: "invalid_memory_proposal", Detail: "need_more_data cannot select reads"}
	}
	seen := map[string]bool{}
	for _, read := range proposal.Reads {
		if _, ok := allowed[read.Ref]; !ok || read.Offset < 0 || read.Limit <= 0 || read.Limit > maxMemoryReadRunes || seen[read.Ref] {
			return proposal, &Error{Code: "invalid_memory_proposal", Detail: "memory selection cites an unavailable or invalid read"}
		}
		seen[read.Ref] = true
	}
	return proposal, nil
}

func parseMemoryRecord(raw string) (memoryRecordProposal, error) {
	return parseMemoryRecordBounded(raw, memoryRecordSchema, 8)
}

func parseMemoryRecordBounded(raw, schema string, maxNotes int) (memoryRecordProposal, error) {
	var proposal memoryRecordProposal
	if err := decodeStrictMemoryProposal(raw, &proposal); err != nil {
		return proposal, err
	}
	if proposal.Schema != schema || proposal.Conflicts != nil || (proposal.State != "complete" && proposal.State != "need_more_data") || proposal.Notes == nil ||
		len(proposal.Notes) > maxNotes || proposal.NextCache == nil || !validMemoryText(*proposal.NextCache, maxMemoryCacheBytes, false) || !validWorkerText(proposal.Reason, 1024, false) {
		return proposal, &Error{Code: "invalid_memory_proposal", Detail: "memory record schema or bounds differ"}
	}
	if proposal.State == "need_more_data" && len(proposal.Notes) != 0 {
		return proposal, &Error{Code: "invalid_memory_proposal", Detail: "need_more_data cannot propose memory writes"}
	}
	return proposal, nil
}

func parseMemoryRecall(raw string) (memoryRecallProposal, error) {
	var proposal memoryRecallProposal
	if err := decodeStrictMemoryProposal(raw, &proposal); err != nil {
		return proposal, err
	}
	if proposal.Schema != memoryRecallSchema || (proposal.State != "complete" && proposal.State != "need_more_data") || proposal.Items == nil ||
		len(proposal.Items) > maxMemorySelectedReads || proposal.NextCache == nil || !validMemoryText(*proposal.NextCache, maxMemoryCacheBytes, false) || !validWorkerText(proposal.Reason, 1024, false) {
		return proposal, &Error{Code: "invalid_memory_proposal", Detail: "memory recall schema or bounds differ"}
	}
	if proposal.State == "need_more_data" && len(proposal.Items) != 0 {
		return proposal, &Error{Code: "invalid_memory_proposal", Detail: "need_more_data cannot return recall items"}
	}
	return proposal, nil
}
