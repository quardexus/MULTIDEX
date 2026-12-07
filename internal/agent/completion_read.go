// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"errors"
	"os"
	"sort"
	"unicode/utf8"
)

type CompletionPage struct {
	Calls     []string `json:"calls"`
	NextAfter string   `json:"next_after,omitempty"`
}

// ListCompletions lists call IDs in lexical order, not chronological order.
// It is discovery over the current directory, not a snapshot across pages.
func (s *Service) ListCompletions(id, after string, limit int) (CompletionPage, error) {
	out := CompletionPage{Calls: []string{}}
	if _, err := s.lookup(id); err != nil {
		return out, err
	}
	if (after != "" && !archiveCallName.MatchString(after)) || limit < 0 || limit > 100 {
		return out, &Error{Code: "invalid", Detail: "invalid completion page"}
	}
	if limit == 0 {
		limit = 50
	}
	calls, err := s.archive.List(id)
	if err != nil {
		return out, &Error{Code: "storage", Detail: err.Error()}
	}
	start := sort.Search(len(calls), func(i int) bool { return calls[i] > after })
	end := min(start+limit, len(calls))
	out.Calls = calls[start:end]
	if end < len(calls) {
		out.NextAfter = calls[end-1]
	}
	return out, nil
}

func (s *Service) completionPrefix(id, call string, seq uint64, size int64) (ArchivePrefix, error) {
	if _, err := s.lookup(id); err != nil {
		return ArchivePrefix{}, err
	}
	if !archiveCallName.MatchString(call) || size < 0 || (seq == 0) != (size == 0) {
		return ArchivePrefix{}, &Error{Code: "invalid", Detail: "invalid completion identity or prefix"}
	}
	var p ArchivePrefix
	var err error
	if seq == 0 {
		p, err = s.archive.Recover(id, call)
	} else {
		p, err = s.archive.RecoverPrefix(id, call, seq, size)
	}
	if err == nil {
		return p, nil
	}
	code := "storage"
	var pathError *os.PathError
	if os.IsNotExist(err) {
		code = "not_found"
	} else if seq > 0 && !errors.As(err, &pathError) {
		code = "invalid"
	}
	return p, &Error{Code: code, Detail: err.Error()}
}

// GetCompletion observes the latest complete records, including an unknown tail.
// A recovered prefix is not a provider-acceptance or power-loss durability claim.
func (s *Service) GetCompletion(id, call string) (ArchivePrefix, error) {
	return s.completionPrefix(id, call, 0, 0)
}

func (s *Service) completionField(id, call, field string, seq uint64, size int64) (ArchivePrefix, error) {
	if seq == 0 || size <= 0 || !archiveFieldName.MatchString(field) {
		return ArchivePrefix{}, &Error{Code: "invalid", Detail: "field and positive seq/bytes prefix are required"}
	}
	p, err := s.completionPrefix(id, call, seq, size)
	if err != nil {
		return p, err
	}
	if _, ok := p.Fields[field]; !ok {
		return p, &Error{Code: "not_found", Detail: "completion field not observed in this prefix"}
	}
	return p, nil
}

// ReadCompletion uses Unicode code-point offsets and returns a bounded window.
// Prefix totals are reconstructed from disk; callers never supply field totals.
func (s *Service) ReadCompletion(id, call, field string, seq uint64, size, offset int64, limit int) (ArchiveWindow, error) {
	if offset < 0 || limit < 0 || limit > 4096 {
		return ArchiveWindow{}, &Error{Code: "invalid", Detail: "invalid completion window"}
	}
	p, err := s.completionField(id, call, field, seq, size)
	if err != nil {
		return ArchiveWindow{}, err
	}
	if offset > p.Fields[field] {
		return ArchiveWindow{}, &Error{Code: "invalid", Detail: "offset exceeds observed field"}
	}
	out, err := s.archive.Read(p, field, offset, limit)
	if err != nil {
		return out, &Error{Code: "storage", Detail: err.Error()}
	}
	return out, nil
}

// SearchCompletion searches one immutable field literally. scanBytes bounds
// the search phase; validating the prefix still scans its records first.
func (s *Service) SearchCompletion(id, call, field, query, cursor string, seq uint64, size int64, limit, scanBytes int) (ArchiveSearch, error) {
	if !utf8.ValidString(query) || utf8.RuneCountInString(query) < 1 || utf8.RuneCountInString(query) > 64 || len(cursor) > 8192 || limit < 0 || limit > 20 || scanBytes < 0 || scanBytes > 1<<20 {
		return ArchiveSearch{}, &Error{Code: "invalid", Detail: "invalid completion search"}
	}
	p, err := s.completionField(id, call, field, seq, size)
	if err != nil {
		return ArchiveSearch{}, err
	}
	out, err := s.archive.Search(p, field, query, cursor, limit, scanBytes)
	if err != nil {
		code := "invalid"
		var pathError *os.PathError
		if errors.As(err, &pathError) {
			code = "storage"
		}
		return out, &Error{Code: code, Detail: err.Error()}
	}
	return out, nil
}
