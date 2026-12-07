// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

const (
	contextCheckpointSchema = "mdx-agent-context-checkpoint/1"
	contextActiveSchema     = "mdx-agent-context-active/1"
)

var contextCheckpointName = regexp.MustCompile(`^checkpoint-[a-f0-9]{32}$`)

type ContextExactTurn struct {
	Number   uint64 `json:"number"`
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
	Reason   string `json:"reason"`
}

type contextExactTurn = ContextExactTurn

type contextSourceBinding struct {
	Ref          string `json:"ref"`
	TurnNumber   uint64 `json:"turn_number"`
	TurnID       string `json:"turn_id"`
	TurnRevision uint64 `json:"turn_revision"`
}

type contextCheckpointRecord struct {
	Schema     string                 `json:"schema"`
	SessionID  string                 `json:"session_id"`
	Request    OptimizationRequest    `json:"request"`
	View       ContextCheckpointView  `json:"view"`
	Sources    []contextSourceBinding `json:"sources"`
	RefAliases []contextRefAlias      `json:"ref_aliases,omitempty"`
}

type contextActiveRef struct {
	Schema    string `json:"schema"`
	SessionID string `json:"session_id"`
	ID        string `json:"id"`
	SHA256    string `json:"sha256"`
}

func checkpointRecordHash(record contextCheckpointRecord) (string, error) {
	copyRecord := record
	copyRecord.View.SHA256 = ""
	raw, err := json.Marshal(copyRecord)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s *diskStore) contextCheckpointRoot(sessionID string) string {
	return filepath.Join(s.root, "context-checkpoints", sessionID)
}

func (s *diskStore) saveContextCandidate(record contextCheckpointRecord) error {
	if !sessionName.MatchString(record.SessionID) || !contextCheckpointName.MatchString(record.View.ID) || record.Schema != contextCheckpointSchema {
		return fmt.Errorf("invalid context checkpoint record")
	}
	dir := s.contextCheckpointRoot(record.SessionID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return s.commit(filepath.Join(dir, record.View.ID+".json"), record)
}

func (s *diskStore) publishContextCheckpoint(sessionID string, view ContextCheckpointView) error {
	if !sessionName.MatchString(sessionID) || !contextCheckpointName.MatchString(view.ID) || len(view.SHA256) != 64 {
		return fmt.Errorf("invalid active context checkpoint")
	}
	active := contextActiveRef{Schema: contextActiveSchema, SessionID: sessionID, ID: view.ID, SHA256: view.SHA256}
	return s.commit(filepath.Join(s.contextCheckpointRoot(sessionID), "active.json"), active)
}

func (s *diskStore) loadContextCandidate(sessionID, checkpointID string) (*contextCheckpointRecord, error) {
	if !sessionName.MatchString(sessionID) || !contextCheckpointName.MatchString(checkpointID) {
		return nil, fmt.Errorf("invalid context checkpoint identity")
	}
	var record contextCheckpointRecord
	if err := readJSON(filepath.Join(s.contextCheckpointRoot(sessionID), checkpointID+".json"), &record); err != nil {
		return nil, err
	}
	hash, err := checkpointRecordHash(record)
	if err != nil || record.Schema != contextCheckpointSchema || record.SessionID != sessionID || record.View.ID != checkpointID || record.View.SHA256 != hash {
		return nil, fmt.Errorf("context checkpoint record differs")
	}
	return &record, nil
}

func (s *diskStore) loadContextCheckpoint(sessionID string) (*contextCheckpointRecord, error) {
	var active contextActiveRef
	if err := readJSON(filepath.Join(s.contextCheckpointRoot(sessionID), "active.json"), &active); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if active.Schema != contextActiveSchema || active.SessionID != sessionID || !contextCheckpointName.MatchString(active.ID) || len(active.SHA256) != 64 {
		return nil, fmt.Errorf("invalid active context checkpoint reference")
	}
	record, err := s.loadContextCandidate(sessionID, active.ID)
	if err != nil {
		return nil, err
	}
	if record.View.ID != active.ID || record.View.SHA256 != active.SHA256 {
		return nil, fmt.Errorf("active context checkpoint hash differs")
	}
	return record, nil
}
