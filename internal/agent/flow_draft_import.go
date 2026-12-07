// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/securematerial"
)

type FlowDraftImport struct {
	Available bool   `json:"available"`
	Text      string `json:"text"`
	SHA256    string `json:"sha256,omitempty"`
}

// LegacyFlowDraft is invoked only by an explicit import request. Startup never
// reads, repairs, migrates or deletes the original user draft.
func (s *Service) LegacyFlowDraft() (FlowDraftImport, error) {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return FlowDraftImport{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	path := s.deps.LegacyFlowDraftPath
	if path == "" {
		return FlowDraftImport{}, nil
	}
	parent := filepath.Dir(path)
	if _, err := os.Lstat(parent); os.IsNotExist(err) {
		return FlowDraftImport{}, nil
	}
	if err := ensureMemoryDirectory(parent, false); err != nil {
		return FlowDraftImport{}, &Error{Code: "storage", Detail: err.Error()}
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return FlowDraftImport{}, nil
	}
	if err != nil {
		return FlowDraftImport{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if !info.Mode().IsRegular() || isMemoryReparsePoint(info) || info.Size() > maxFlowDraftBytes {
		return FlowDraftImport{}, &Error{Code: "storage", Detail: "legacy flow draft is not a bounded regular file"}
	}
	raw, err := securematerial.ReadBounded(path, maxFlowDraftBytes)
	if err != nil {
		return FlowDraftImport{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if !utf8.Valid(raw) {
		return FlowDraftImport{}, &Error{Code: "storage", Detail: "legacy flow draft is not UTF-8"}
	}
	return FlowDraftImport{Available: true, Text: string(raw), SHA256: hashString(string(raw))}, nil
}
