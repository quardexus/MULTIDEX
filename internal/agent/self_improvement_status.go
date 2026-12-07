// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import "time"

// LessonEvidence exposes provenance and counters, never saved arguments/goals.
// It is returned through the existing owner-validated memory status surface.
type LessonEvidence struct {
	ID              string    `json:"id"`
	Capability      string    `json:"capability"`
	App             string    `json:"app,omitempty"`
	SourceSessionID string    `json:"source_session_id,omitempty"`
	SourceTurnID    string    `json:"source_turn_id,omitempty"`
	WorkingArgsHash string    `json:"working_args_hash,omitempty"`
	Updated         time.Time `json:"updated"`
	Hits            int       `json:"hits"`
}

type SelfImprovementStatus struct {
	Enabled      bool             `json:"enabled"`
	Count        int              `json:"count"`
	StorageError string           `json:"storage_error,omitempty"`
	Lessons      []LessonEvidence `json:"lessons"`
}

func (b *lessonBook) status(enabled bool) *SelfImprovementStatus {
	status := &SelfImprovementStatus{Enabled: enabled, Lessons: []LessonEvidence{}}
	// OFF performs no lesson-store reads, as with the rest of Smart Memory.
	if !enabled {
		return status
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	lessons, err := b.load()
	status.StorageError = b.storageError
	if err != nil {
		status.StorageError = "lesson_store_read_failed"
		return status
	}
	for _, lesson := range lessons {
		status.Lessons = append(status.Lessons, LessonEvidence{ID: lesson.ID, Capability: lesson.Capability, App: lesson.App,
			SourceSessionID: lesson.SourceSessionID, SourceTurnID: lesson.SourceTurnID, WorkingArgsHash: lesson.WorkingArgsHash,
			Updated: lesson.Updated, Hits: lesson.Hits})
	}
	status.Count = len(status.Lessons)
	return status
}
