// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"time"
)

const (
	memoryRecordPurpose     = "memory_record"
	memoryRecallPurpose     = "memory_recall"
	memoryOperationExplicit = "explicit"
)

// MemoryPreference is the persisted authority for memory and automatic recall.
// Disabling autosearch leaves recording and explicitly requested recall enabled.
type MemoryPreference interface {
	SmartMemoryEnabled() (bool, error)
	SetSmartMemoryEnabled(bool) error
	SmartMemoryAutosearch() (bool, error)
	SetSmartMemoryAutosearch(bool) error
}

// SelfImprovementPreference is the optional authority for lesson recording.
// SelfImprovement reports the effective value (off while Smart Memory is
// off); SetSelfImprovement refuses true while Smart Memory is off.
type SelfImprovementPreference interface {
	SelfImprovement() (bool, error)
	SetSelfImprovement(bool) error
}

type MemoryOperationView struct {
	ID           string               `json:"id"`
	SessionID    string               `json:"session_id"`
	ParentTurnID string               `json:"parent_turn_id"`
	ParentStepID string               `json:"parent_step_id,omitempty"`
	RequestID    string               `json:"request_id"`
	Kind         string               `json:"kind"`
	Trigger      string               `json:"trigger"`
	Mode         string               `json:"mode,omitempty"`
	State        string               `json:"state"`
	Provider     string               `json:"provider"`
	Model        string               `json:"model,omitempty"`
	EnableEpoch  uint64               `json:"enable_epoch"`
	Base         MemorySnapshot       `json:"base"`
	Jobs         []WorkerView         `json:"jobs"`
	Commit       *MemoryCommitReceipt `json:"commit,omitempty"`
	Recall       *MemoryRecallResult  `json:"recall,omitempty"`
	CreatedAt    time.Time            `json:"created_at"`
	StartedAt    *time.Time           `json:"started_at,omitempty"`
	FinishedAt   *time.Time           `json:"finished_at,omitempty"`
	Durable      bool                 `json:"durable"`
	Replayed     bool                 `json:"replayed,omitempty"`
	Error        string               `json:"error,omitempty"`
}

// MemoryOperationRequest contains only model-visible operation input. Kind and
// Trigger are filled by the host dispatcher; routes and sources are always
// derived from the owned parent turn and durable stores. Content is optional
// explicit record material, distinct from host-selected conversation evidence.
type MemoryOperationRequest struct {
	RequestID string `json:"request_id"`
	Kind      string `json:"-"`
	Trigger   string `json:"-"`
	Objective string `json:"objective,omitempty"`
	Content   string `json:"content,omitempty"`
}

type MemoryRecallSource struct {
	Source     MemoryNoteSource `json:"source"`
	Offset     int64            `json:"offset"`
	NextOffset int64            `json:"next_offset"`
	Total      int64            `json:"total"`
	TextSHA256 string           `json:"text_sha256"`
}

type MemoryRecallResult struct {
	Text    string               `json:"text"`
	Sources []MemoryRecallSource `json:"sources"`
}

type MemoryStatus struct {
	Enabled    bool                  `json:"enabled"`
	Autosearch bool                  `json:"autosearch"`
	Epoch      uint64                `json:"epoch,omitempty"`
	SessionID  string                `json:"session_id"`
	Store      *MemorySnapshot       `json:"store,omitempty"`
	Operations []MemoryOperationView `json:"operations"`
	Error      string                `json:"error,omitempty"`

	// SelfImprovement is the saved choice in effect: false while Smart Memory
	// is off. Absent when the host has no self-improvement authority.
	SelfImprovement       *bool                  `json:"self_improvement,omitempty"`
	SelfImprovementStatus *SelfImprovementStatus `json:"self_improvement_status,omitempty"`

	// Regroup is the background regrouping of crowded folders in the note
	// store this session uses.
	Regroup *MemoryRegroupStatus `json:"regroup,omitempty"`
}

// MemoryRegroupStatus reports background regrouping: what it is doing now and
// the regroups published lately, newest first.
type MemoryRegroupStatus struct {
	// State is idle, scheduled, running, blocked (an unfinished memory
	// operation holds the store), failed, saturated or cancelled.
	State  string     `json:"state"`
	Folder string     `json:"folder,omitempty"`
	Detail string     `json:"detail,omitempty"`
	At     *time.Time `json:"at,omitempty"`
	// Crowded lists folders still above the threshold after the last check,
	// with the reason each stays.
	Crowded []MemoryCrowdedFolder `json:"crowded,omitempty"`
	Recent  []MemoryRegroupRecord `json:"recent,omitempty"`
}

type MemoryCrowdedFolder struct {
	Folder  string `json:"folder"`
	Entries int    `json:"entries"`
	Reason  string `json:"reason"`
}

// MemoryRegroupRecord is one published regroup: when, which folder, how many
// entries and notes moved, and into which new subfolders.
type MemoryRegroupRecord struct {
	At     time.Time            `json:"at"`
	Folder string               `json:"folder"`
	Before int                  `json:"before"`
	After  int                  `json:"after"`
	Moved  int                  `json:"moved"`
	Notes  int                  `json:"notes"`
	By     string               `json:"by"` // memory_worker or lexical
	Detail string               `json:"detail,omitempty"`
	Groups []MemoryRegroupGroup `json:"groups"`
}

type MemoryRegroupGroup struct {
	Folder  string   `json:"folder"`
	Count   int      `json:"count"`
	Entries []string `json:"entries,omitempty"`
}
