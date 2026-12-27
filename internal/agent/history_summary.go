// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

// This is an advisory catalogue, never execution or recovery evidence. A
// selected conversation still passes the complete diskStore.load validation.
type historyIndex struct {
	Schema        string               `json:"schema"`
	SessionID     string               `json:"session_id"`
	MetaSHA256    string               `json:"meta_sha256"`
	DirectoryTime int64                `json:"directory_time"`
	Turns         int                  `json:"turns,omitempty"` // turn files, to tell a new turn from another change of the folder
	First         historyFileStamp     `json:"first"`
	Last          historyFileStamp     `json:"last"`
	Summary       historySummaryFields `json:"summary"`
}

type historyFileStamp struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Time int64  `json:"time"`
}

type historySummaryFields struct {
	Title          string     `json:"title"`
	Provider       string     `json:"provider,omitempty"`
	Model          string     `json:"model,omitempty"`
	Effort         string     `json:"effort,omitempty"`
	State          string     `json:"state"`
	LastActive     time.Time  `json:"last_active"`
	LastFinishedAt *time.Time `json:"last_finished_at,omitempty"`
	MessageCount   *int       `json:"message_count,omitempty"`
}

func cloneTimePtr(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func historyFields(summary SessionSummary) historySummaryFields {
	return historySummaryFields{summary.Title, summary.Provider, summary.Model, summary.Effort, summary.State, summary.LastActive, cloneTimePtr(summary.LastFinishedAt), summary.MessageCount}
}

func (f historySummaryFields) summary() *SessionSummary {
	return &SessionSummary{Title: f.Title, Provider: f.Provider, Model: f.Model, Effort: f.Effort, State: f.State, LastActive: f.LastActive, LastFinishedAt: cloneTimePtr(f.LastFinishedAt), MessageCount: f.MessageCount}
}

func historyMetaHash(meta sessionMeta) string {
	meta.System = "" // follows the running version, not the conversation
	raw, _ := json.Marshal(meta)
	return sha256Hex(raw)
}

func historyStamp(directory, name string) (historyFileStamp, error) {
	if !turnName.MatchString(name) {
		return historyFileStamp{}, fmt.Errorf("invalid history file identity")
	}
	info, err := os.Lstat(filepath.Join(directory, name))
	if err != nil {
		return historyFileStamp{}, err
	}
	if !info.Mode().IsRegular() || isMemoryReparsePoint(info) {
		return historyFileStamp{}, fmt.Errorf("history is not a regular file")
	}
	return historyFileStamp{name, info.Size(), info.ModTime().UnixNano()}, nil
}

func (s *diskStore) historyIndexPath(id string) string {
	return filepath.Join(s.root, "history-index", id+".json")
}

func (s *diskStore) historySummary(meta sessionMeta) (*SessionSummary, error) {
	directory := filepath.Join(s.root, meta.ID)
	info, err := os.Stat(directory)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if turnName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	var index historyIndex
	indexDirectory, indexDirectoryErr := attachmentDirectoryPath(s.root, false, "history-index")
	var cached []byte
	if indexDirectoryErr == nil {
		cached, _ = securematerial.ReadBounded(filepath.Join(indexDirectory, meta.ID+".json"), 16<<10)
	}
	var cachedCount *int
	if len(cached) != 0 && json.Unmarshal(cached, &index) == nil &&
		(index.Schema == "mdx-agent-history-index/2" || index.Schema == "mdx-agent-history-index/1") &&
		index.SessionID == meta.ID && (index.DirectoryTime == info.ModTime().UnixNano() || index.Turns == len(names)) &&
		index.First.Name == names[0] && index.Last.Name == names[len(names)-1] {
		first, firstErr := historyStamp(directory, index.First.Name)
		last, lastErr := historyStamp(directory, index.Last.Name)
		if firstErr == nil && lastErr == nil && first == index.First && last == index.Last && validHistorySummaryState(index.Summary.State) && len(index.Summary.Title) <= 160 &&
			len(index.Summary.Provider) <= 256 && len(index.Summary.Model) <= 256 && len(index.Summary.Effort) <= 32 &&
			!index.Summary.LastActive.IsZero() && (index.Summary.MessageCount == nil || *index.Summary.MessageCount >= 0) {
			if index.Schema == "mdx-agent-history-index/2" && index.MetaSHA256 == historyMetaHash(meta) {
				return index.Summary.summary(), nil
			}
			if index.Summary.MessageCount != nil {
				count := *index.Summary.MessageCount
				cachedCount = &count
			}
		}
	}
	// Read only catalogue endpoints for releases that have no cache yet (or v1
	// index upgrades). The potentially large middle remains untouched.
	first, err := s.historyEndpoint(meta, names[0])
	if err != nil {
		return nil, err
	}
	last := first
	if len(names) > 1 {
		last, err = s.historyEndpoint(meta, names[len(names)-1])
		if err != nil {
			return nil, err
		}
	}
	conv := &conversation{meta: meta, turns: []Turn{first, last}}
	if len(names) == 1 {
		conv.turns = []Turn{first}
		conv.loaded = true
	}
	summary := summaryLocked(conv)
	if summary.MessageCount == nil && cachedCount != nil {
		count := *cachedCount
		summary.MessageCount = &count
	}
	s.persistHistorySummary(meta, summary, names[0], names[len(names)-1], len(names))
	return &summary, nil
}

func (s *diskStore) historyEndpoint(meta sessionMeta, name string) (Turn, error) {
	var saved savedTurn
	if err := readJSON(filepath.Join(s.root, meta.ID, name), &saved); err != nil {
		return Turn{}, err
	}
	turn := saved.Turn
	version := saved.Schema == turnSchema && saved.PromptVersion == "chat/1" && turn.Mode == ""
	if isToolsMode(turn.Mode) {
		version = saved.Schema == toolsTurnSchema && saved.PromptVersion == turn.Mode
	}
	if !version || turn.Mode != meta.Mode || !equalFlowPins(turn.Flow, meta.Flow) || turn.Number == 0 ||
		fmt.Sprintf("%012d.json", turn.Number) != name || turn.ID == "" || turn.RequestID == "" || turn.Revision == 0 {
		return Turn{}, fmt.Errorf("invalid conversation catalogue endpoint")
	}
	switch turn.State {
	case "running", "completed", "incomplete", "failed", "interrupted":
	default:
		return Turn{}, fmt.Errorf("invalid conversation catalogue state")
	}
	return turn, nil
}

// persistHistory needs the write gate, but not conversation.mu: the list and every opening wait for that.
func (s *Service) persistHistory(conv *conversation) {
	conv.mu.Lock()
	if conv.legacy != nil || conv.meta.Internal != nil || !conv.loaded || conv.storageError != "" || len(conv.turns) == 0 || conv.revision != conv.durable {
		conv.mu.Unlock()
		return
	}
	meta, summary, turns, first, last := conv.meta, summaryLocked(conv), len(conv.turns), conv.turns[0].Number, conv.turns[len(conv.turns)-1].Number
	conv.mu.Unlock()
	s.store.persistHistorySummary(meta, summary, fmt.Sprintf("%012d.json", first), fmt.Sprintf("%012d.json", last), turns)
}

// persistHistoryBehind does it once the caller has given the write gate back.
func (s *Service) persistHistoryBehind(conv *conversation) {
	s.behind.Go(func() {
		s.admissions.RLock()
		defer s.admissions.RUnlock()
		if s.isClosed() || s.sessionDeleted(conv.meta.ID) {
			return
		}
		conv.writes.Lock()
		defer conv.writes.Unlock()
		s.persistHistory(conv)
	})
}

func (s *diskStore) persistHistorySummary(meta sessionMeta, summary SessionSummary, firstName, lastName string, turns int) {
	directory := filepath.Join(s.root, meta.ID)
	info, err := os.Stat(directory)
	if err != nil {
		return
	}
	first, err := historyStamp(directory, firstName)
	if err != nil {
		return
	}
	last, err := historyStamp(directory, lastName)
	if err != nil {
		return
	}
	index := historyIndex{Schema: "mdx-agent-history-index/2", SessionID: meta.ID, MetaSHA256: historyMetaHash(meta), DirectoryTime: info.ModTime().UnixNano(), Turns: turns, First: first, Last: last, Summary: historyFields(summary)}
	raw, err := json.Marshal(index)
	if err != nil || len(raw) > 16<<10 {
		return
	}
	// A missing or stale cache only costs a small endpoint read next time.
	// Cache failure must never change whether a provider result is durable.
	if _, err := attachmentDirectoryPath(s.root, true, "history-index"); err != nil {
		return
	}
	if previous, err := securematerial.ReadBounded(s.historyIndexPath(meta.ID), 16<<10); err == nil && bytes.Equal(previous, raw) {
		return
	}
	_ = securematerial.AtomicWrite(s.historyIndexPath(meta.ID), raw, 16<<10)
}

func validHistorySummaryState(state string) bool {
	switch state {
	case "running", "completed", "incomplete", "failed", "interrupted":
		return true
	default:
		return false
	}
}

func (s *Service) startupNeedsRecovery(conv *conversation) bool {
	if conv.storageError != "" || conv.history != nil && conv.history.State == "running" {
		return true
	}
	var queue messageQueue
	err := readJSON(filepath.Join(s.store.root, conv.meta.ID, "message-queue.json"), &queue)
	if os.IsNotExist(err) {
		return false
	}
	if err != nil || queue.Schema != messageQueueSchema || queue.Revision == 0 {
		return true
	}
	for _, item := range queue.Items {
		if !queueTerminal(item.State) || item.DeliveryUncertain {
			return true
		}
	}
	return false
}

// Retain the original visible-message convention when a full history is loaded.
func visibleHistoryMessages(turns []Turn) int {
	count := 0
	for _, turn := range turns {
		if turn.Text != "" || len(turn.Attachments) != 0 {
			count++
		}
		count += len(turn.Steering)
		answer := turn.Output
		if answer == "" && turn.State != "completed" {
			answer = turn.Draft
		}
		if strings.TrimSpace(answer) != "" {
			count++
		}
	}
	return count
}
