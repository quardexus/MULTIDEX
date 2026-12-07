// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const flowDraftSchema = "mdx-flow-editor-draft/1"
const maxFlowDraftRecordBytes = maxFlowDraftBytes + 4096

type FlowDraft struct {
	Schema    string          `json:"schema"`
	Profile   FlowRef         `json:"profile"`
	Revision  uint64          `json:"revision"`
	SHA256    string          `json:"sha256"`
	Document  json.RawMessage `json:"document"`
	Counts    FlowDraftCounts `json:"counts"`
	UpdatedAt *time.Time      `json:"updated_at,omitempty"`
}

type FlowDraftUpdate struct {
	Profile          FlowRef         `json:"profile"`
	ExpectedRevision uint64          `json:"expected_revision"`
	Document         json.RawMessage `json:"document"`
}

func ParseFlowDraftUpdate(raw []byte) (FlowDraftUpdate, error) {
	var request FlowDraftUpdate
	if len(raw) > maxFlowDraftRecordBytes {
		return request, &Error{Code: "invalid", Detail: "flow draft update exceeds its byte limit"}
	}
	if err := decodeMemoryJSON(raw, &request); err != nil {
		return request, &Error{Code: "invalid", Detail: err.Error()}
	}
	return request, nil
}

func validFlowDraftRef(profile FlowRef) bool {
	return flowProfileID.MatchString(profile.ID) && profile.Revision > 0
}

func (s *Service) flowDraftPath(profile FlowRef) string {
	return filepath.Join(s.store.root, "flow-editor-v1", profile.ID+"@"+strconv.FormatUint(profile.Revision, 10)+".json")
}

// Caller owns the flow config lock. Both configuration edits and current-profile
// draft writes use it, so a save cannot cross a concurrent profile revision.
func (s *Service) readFlowDraftLocked(profile FlowRef) (FlowDraft, error) {
	blank := FlowDraft{Schema: flowDraftSchema, Profile: profile}
	path := s.flowDraftPath(profile)
	if err := ensureMemoryDirectory(s.store.root, false); err != nil {
		return blank, err
	}
	if _, err := os.Lstat(filepath.Dir(path)); os.IsNotExist(err) {
		return blank, nil
	}
	if err := ensureMemoryDirectory(filepath.Dir(path), false); err != nil {
		return blank, err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return blank, nil
	}
	if err != nil {
		return blank, err
	}
	if !info.Mode().IsRegular() || isMemoryReparsePoint(info) || info.Size() > maxFlowDraftRecordBytes {
		return blank, fmt.Errorf("flow draft is not a bounded regular file")
	}
	raw, err := securematerial.ReadBounded(path, maxFlowDraftRecordBytes)
	if err != nil {
		return blank, err
	}
	var saved FlowDraft
	if err = decodeMemoryJSON(raw, &saved); err != nil {
		return blank, err
	}
	counts, err := ValidateFlowDraft(saved.Document)
	if err != nil {
		return blank, err
	}
	if saved.Schema != flowDraftSchema || saved.Profile != profile || saved.Revision == 0 || saved.SHA256 != hashString(string(saved.Document)) || saved.Counts != counts || saved.UpdatedAt == nil || saved.UpdatedAt.IsZero() {
		return blank, fmt.Errorf("flow draft saved identity or hash differs")
	}
	return saved, nil
}

func (s *Service) GetFlowDraft(profile FlowRef) (FlowDraft, error) {
	if !validFlowDraftRef(profile) {
		return FlowDraft{}, &Error{Code: "invalid", Detail: "flow draft profile identity is invalid"}
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return FlowDraft{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if s.flow == nil {
		return FlowDraft{}, &Error{Code: "invalid", Detail: "flow configuration is unavailable"}
	}
	s.flow.mu.Lock()
	defer s.flow.mu.Unlock()
	draft, err := s.readFlowDraftLocked(profile)
	if err != nil {
		return FlowDraft{}, &Error{Code: "storage", Detail: err.Error()}
	}
	return draft, nil
}

func (s *Service) UpdateFlowDraft(request FlowDraftUpdate) (FlowDraft, error) {
	if !validFlowDraftRef(request.Profile) {
		return FlowDraft{}, &Error{Code: "invalid", Detail: "flow draft profile identity is invalid"}
	}
	counts, err := ValidateFlowDraft(request.Document)
	if err != nil {
		return FlowDraft{}, err
	}
	// Persist the exact canonical JSON value returned by the API. Legacy import
	// sources remain separate and untouched; this new record has its own hash.
	canonical, err := json.Marshal(request.Document)
	if err != nil {
		return FlowDraft{}, err
	}
	document := json.RawMessage(canonical)
	if len(document) > maxFlowDraftBytes {
		return FlowDraft{}, &Error{Code: "invalid", Detail: "canonical flow draft exceeds its byte limit"}
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return FlowDraft{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if s.flow == nil {
		return FlowDraft{}, &Error{Code: "invalid", Detail: "flow configuration is unavailable"}
	}
	s.flow.mu.Lock()
	defer s.flow.mu.Unlock()
	config, found, err := s.flow.readLocked()
	if err != nil {
		return FlowDraft{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if !found {
		config = cloneFlowConfig(s.flow.initial)
	}
	if _, err = resolveFlowPin(config, &request.Profile); err != nil {
		return FlowDraft{}, &Error{Code: "conflict", Detail: "flow draft profile is no longer current"}
	}
	prior, err := s.readFlowDraftLocked(request.Profile)
	if err != nil {
		return FlowDraft{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if prior.Revision != request.ExpectedRevision {
		return FlowDraft{}, &Error{Code: "conflict", Detail: "flow draft revision changed"}
	}
	if bytes.Equal(prior.Document, document) {
		return prior, nil
	}
	if prior.Revision == ^uint64(0) {
		return FlowDraft{}, &Error{Code: "exhausted", Detail: "flow draft revision is exhausted"}
	}
	// A first draft must bind to a durable profile identity, even if no caller
	// has opened the runtime configuration yet. A later constructor default
	// must not reuse core@1 for different content beneath this draft.
	if !found {
		if err := s.flow.writeLocked(config); err != nil {
			return FlowDraft{}, &Error{Code: "storage", Detail: err.Error()}
		}
	}
	now := time.Now().UTC()
	next := FlowDraft{Schema: flowDraftSchema, Profile: request.Profile, Revision: prior.Revision + 1, SHA256: hashString(string(document)), Document: document, Counts: counts, UpdatedAt: &now}
	raw, err := json.Marshal(next)
	if err != nil {
		return FlowDraft{}, err
	}
	path := s.flowDraftPath(request.Profile)
	if err = ensureMemoryDirectory(filepath.Dir(path), true); err != nil {
		return FlowDraft{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if err = s.store.write(path, raw, maxFlowDraftRecordBytes); err != nil {
		actual, readErr := s.readFlowDraftLocked(request.Profile)
		if readErr == nil {
			readback, _ := json.Marshal(actual)
			if bytes.Equal(raw, readback) {
				return actual, nil
			}
		}
		return FlowDraft{}, &Error{Code: "storage", Detail: err.Error()}
	}
	return next, nil
}
