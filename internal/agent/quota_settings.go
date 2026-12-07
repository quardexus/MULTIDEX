// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// QuotaSettings controls only waiting after an authoritative CLI quota failure.
// It cannot authorize replay of an uncertain provider call or change its route.
type QuotaSettings struct {
	AutoContinue    bool       `json:"auto_continue"`
	IntervalMinutes int        `json:"interval_minutes"`
	Revision        uint64     `json:"revision"`
	UpdatedAt       *time.Time `json:"updated_at,omitempty"`
}

type QuotaSettingsUpdate struct {
	AutoContinue     *bool   `json:"auto_continue"`
	IntervalMinutes  int     `json:"interval_minutes"`
	ExpectedRevision *uint64 `json:"expected_revision"`
}

var quotaIntervals = [...]int{5, 15, 30, 60, 120, 240, 480, 1440}

func validQuotaInterval(minutes int) bool {
	for _, value := range quotaIntervals {
		if value == minutes {
			return true
		}
	}
	return false
}

type quotaSettingsRecord struct {
	Schema string `json:"schema"`
	QuotaSettings
}

func (s *Service) loadQuotaSettingsLocked(conv *conversation) {
	if conv.quotaSettingsLoaded {
		return
	}
	conv.quotaSettingsLoaded = true
	conv.quotaSettings = QuotaSettings{AutoContinue: true, IntervalMinutes: 60}
	if conv.legacy != nil {
		return
	}
	var record quotaSettingsRecord
	err := readJSON(filepath.Join(s.store.root, conv.meta.ID, "quota-settings.json"), &record)
	if os.IsNotExist(err) {
		return
	}
	if err == nil && (record.Schema != "mdx-agent-quota-settings/1" || !validQuotaInterval(record.IntervalMinutes) || record.Revision == 0 || record.Revision > 9007199254740991 || record.UpdatedAt == nil || record.UpdatedAt.IsZero()) {
		err = fmt.Errorf("invalid saved quota settings")
	}
	if err != nil {
		conv.quotaSettingsError = err.Error()
		return
	}
	conv.quotaSettings = record.QuotaSettings
}

func (s *Service) GetQuotaSettings(id string) (QuotaSettings, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return QuotaSettings{}, err
	}
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	s.loadQuotaSettingsLocked(conv)
	if conv.quotaSettingsError != "" {
		return QuotaSettings{}, &Error{Code: "storage", Detail: conv.quotaSettingsError}
	}
	return conv.quotaSettings, nil
}

func (s *Service) SetQuotaSettings(ctx context.Context, id string, update QuotaSettingsUpdate) (QuotaSettings, error) {
	if update.AutoContinue == nil || update.ExpectedRevision == nil || !validQuotaInterval(update.IntervalMinutes) {
		return QuotaSettings{}, &Error{Code: "invalid", Detail: "quota settings require auto_continue, interval_minutes (5,15,30,60,120,240,480,1440) and expected_revision"}
	}
	if err := ctx.Err(); err != nil {
		return QuotaSettings{}, err
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return QuotaSettings{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	conv, err := s.lookup(id)
	if err != nil {
		return QuotaSettings{}, err
	}
	s.loadPrepared(conv)
	conv.mu.Lock()
	if conv.legacy != nil {
		conv.mu.Unlock()
		return QuotaSettings{}, &Error{Code: "read_only", Detail: "legacy conversations are read-only archives"}
	}
	s.loadQuotaSettingsLocked(conv)
	current := conv.quotaSettings
	if conv.quotaSettingsError != "" {
		detail := conv.quotaSettingsError
		conv.mu.Unlock()
		return current, &Error{Code: "storage", Detail: detail}
	}
	if current.Revision > 0 && current.AutoContinue == *update.AutoContinue && current.IntervalMinutes == update.IntervalMinutes {
		conv.mu.Unlock()
		return current, nil
	}
	if current.Revision != *update.ExpectedRevision {
		conv.mu.Unlock()
		return current, &Error{Code: "conflict", Detail: "quota settings changed in another view"}
	}
	if current.Revision >= 9007199254740991 {
		conv.mu.Unlock()
		return current, &Error{Code: "storage", Detail: "quota settings revision limit reached"}
	}
	now := time.Now().UTC()
	next := QuotaSettings{AutoContinue: *update.AutoContinue, IntervalMinutes: update.IntervalMinutes, Revision: current.Revision + 1, UpdatedAt: &now}
	if err := s.store.commit(filepath.Join(s.store.root, id, "quota-settings.json"), quotaSettingsRecord{"mdx-agent-quota-settings/1", next}); err != nil {
		conv.mu.Unlock()
		return current, &Error{Code: "storage", Detail: err.Error()}
	}
	conv.quotaSettings = next
	var wake chan struct{}
	if conv.active != nil {
		wake = conv.active.quotaWake
	}
	event := Event{SessionID: id, Revision: conv.revision}
	conv.mu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	s.publish(event)
	return next, nil
}

// Backoff is a visible per-session preference, not a hidden multiplier. A
// simultaneous user edit wins because the same preference lock serializes it.
func (s *Service) advanceQuotaInterval(conv *conversation) (QuotaSettings, error) {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return QuotaSettings{}, context.Canceled
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	s.loadQuotaSettingsLocked(conv)
	current := conv.quotaSettings
	if conv.quotaSettingsError != "" {
		return current, &Error{Code: "storage", Detail: conv.quotaSettingsError}
	}
	nextMinutes := quotaDelayMinutes(current.IntervalMinutes, 2)
	if nextMinutes == current.IntervalMinutes {
		return current, nil
	}
	if current.Revision >= 9007199254740991 {
		return current, &Error{Code: "storage", Detail: "quota settings revision limit reached"}
	}
	now := time.Now().UTC()
	next := current
	next.IntervalMinutes, next.Revision, next.UpdatedAt = nextMinutes, current.Revision+1, &now
	if err := s.store.commit(filepath.Join(s.store.root, conv.meta.ID, "quota-settings.json"), quotaSettingsRecord{"mdx-agent-quota-settings/1", next}); err != nil {
		return current, &Error{Code: "storage", Detail: err.Error()}
	}
	conv.quotaSettings = next
	return next, nil
}
