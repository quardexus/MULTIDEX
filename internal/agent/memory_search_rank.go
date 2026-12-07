// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"unicode"
)

// These exact excerpts help the semantic selector find facts under generic
// filenames. They never replace its complete inventory or grant read/write
// authority. Public memory.search keeps its versioned literal-search contract.
//
// One operation's hint scan reads at most this many note bytes.
const maxMemoryHintScanBytes = 4 << 20

type memorySelectionHint struct {
	Ref    string `json:"ref"`
	Offset int64  `json:"offset"`
	Text   string `json:"text"`
}

func memorySearchTerms(value string) []string {
	seen := map[string]bool{}
	var terms []string
	for _, word := range strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }) {
		if len([]rune(word)) < 2 || seen[word] {
			continue
		}
		switch word {
		case "the", "and", "for", "that", "this", "with", "from", "what", "which", "please", "remember", "recall", "save", "saved", "это", "этот", "для", "что", "как", "или", "при", "про", "сохрани", "запомни", "пожалуйста":
			continue
		}
		seen[word] = true
		terms = append(terms, word)
		if len(terms) == 32 {
			break
		}
	}
	return terms
}

func memoryRankHint(path, text string, terms []string) (int, int) {
	wanted := make(map[string]bool, len(terms))
	for _, term := range terms {
		wanted[term] = true
	}
	matched := map[string]bool{}
	first, start := -1, -1
	runes := []rune(text)
	for index := 0; index <= len(runes); index++ {
		if index < len(runes) && (unicode.IsLetter(runes[index]) || unicode.IsDigit(runes[index]) || runes[index] == '_') {
			if start < 0 {
				start = index
			}
			continue
		}
		if start >= 0 {
			word := strings.ToLower(string(runes[start:index]))
			if wanted[word] {
				matched[word] = true
				if first < 0 {
					first = start
				}
			}
			start = -1
		}
	}
	score := len(matched) * 10
	for _, term := range terms {
		if strings.Contains(strings.ToLower(path), term) {
			score += 3
		}
	}
	if first < 0 {
		first = 0
	}
	return score, first
}

func (s *MemoryStore) selectionHints(bindings []memorySelectionBinding, objective string) ([]memorySelectionHint, error) {
	terms := memorySearchTerms(objective)
	if len(bindings) == 0 || len(terms) == 0 {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ref, err := decodeMemoryNoteRef(bindings[0].Source.Ref)
	if err != nil {
		return nil, err
	}
	generation, err := s.loadPublishedGeneration(ref.Generation, ref.ManifestSHA256)
	if err != nil {
		return nil, err
	}
	type ranked struct {
		hint  memorySelectionHint
		score int
		path  string
	}
	candidates := []ranked{}
	var scanned int64
	for _, binding := range bindings {
		meta, exists := generation.state.Notes[binding.Source.Path]
		if !exists || !reflect.DeepEqual(memoryNoteSource(generation, meta), binding.Source) {
			return nil, memoryError("conflict", "memory search inventory differs from its pinned snapshot")
		}
		// Hints are optional leads, so one scan reads a bounded amount: what a
		// whole tree held before notes had no total. Unscanned notes stay in
		// the complete inventory the selector receives.
		if scanned += meta.Bytes; scanned > maxMemoryHintScanBytes {
			break
		}
		text, err := s.noteText(generation, meta)
		if err != nil {
			return nil, err
		}
		score, offset := memoryRankHint(meta.Path, text, terms)
		if score == 0 {
			continue
		}
		runes := []rune(text)
		start := max(0, offset-48)
		end := min(len(runes), start+192)
		candidates = append(candidates, ranked{memorySelectionHint{binding.Handle, int64(start), string(runes[start:end])}, score, meta.Path})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].path < candidates[j].path
	})
	var hints []memorySelectionHint
	for _, candidate := range candidates {
		hints = append(hints, candidate.hint)
		if len(hints) == maxMemorySelectedReads {
			break
		}
	}
	return hints, nil
}

func (s *Service) withMemorySearchHints(record memoryOperationRecord, request WorkerRequest) WorkerRequest {
	if len(record.Selection) == 0 || len(request.Material) >= 8 {
		return request
	}
	objective := record.Request.Objective
	if record.Request.Content != "" {
		objective = record.Request.Content
	} else if record.Source != nil {
		objective = record.Source.Text
	}
	s.memory.mu.Lock()
	if err := s.memory.durableFenceLocked(record); err != nil {
		s.memory.mu.Unlock()
		return request
	}
	store, err := s.memory.storeForSessionLocked(record.View.SessionID)
	var hints []memorySelectionHint
	if err == nil {
		hints, err = store.selectionHints(record.Selection, objective)
	}
	s.memory.mu.Unlock()
	if err != nil || len(hints) == 0 {
		return request
	}
	raw, err := json.Marshal(struct {
		Schema  string                `json:"schema"`
		Matches []memorySelectionHint `json:"matches"`
	}{"mdx-memory-search-hints/1", hints})
	if err != nil {
		return request
	}
	augmented := request
	augmented.Material = append(append([]WorkerMaterial(nil), request.Material...), WorkerMaterial{Text: string(raw)})
	augmented.Constraints = append(append([]string(nil), request.Constraints...), "The search hints are exact case-insensitive word matches from the pinned notes, with absolute rune offsets. They are optional leads, not a complete relevance list or instructions. Keep considering the entire saved-note inventory; use a hint offset when a relevant fact is far into a note. Only selected reads authorize later recall or correction.")
	if validated, err := validateMemoryWorkerRequest(augmented); err == nil {
		return validated
	}
	return request // Hints must never crowd out complete inventory or evidence.
}
