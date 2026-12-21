// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"encoding/base64"
	"encoding/json"
	"sort"
	"time"
)

type HistoryPage struct {
	Sessions   []SessionSummary `json:"sessions"`
	Active     []SessionSummary `json:"active,omitempty"`
	Total      int              `json:"total"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

type sessionHistoryCursor struct {
	Time time.Time `json:"time"`
	ID   string    `json:"id"`
}

// ListOwnerPage uses an activity/identity cursor, so deleting or inserting
// earlier entries cannot shift an offset and skip an untouched older session.
func (s *Service) ListOwnerPage(owner AgentOwner, limit int, cursor string) (HistoryPage, error) {
	if !validAgentOwner(owner) || limit < 1 || limit > 200 {
		return HistoryPage{}, &Error{Code: "invalid", Detail: "invalid history page"}
	}
	var after sessionHistoryCursor
	if cursor != "" {
		if len(cursor) > 512 {
			return HistoryPage{}, &Error{Code: "invalid", Detail: "invalid history cursor"}
		}
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || json.Unmarshal(raw, &after) != nil || after.ID == "" {
			return HistoryPage{}, &Error{Code: "invalid", Detail: "invalid history cursor"}
		}
	}
	all := s.historySummaries(&owner)
	page := HistoryPage{Sessions: []SessionSummary{}, Total: len(all)}
	start := 0
	if cursor != "" {
		start = sort.Search(len(all), func(i int) bool {
			return all[i].LastActive.Before(after.Time) || all[i].LastActive.Equal(after.Time) && all[i].ID > after.ID
		})
	}
	end := min(start+limit, len(all))
	page.Sessions = all[start:end]
	if end < len(all) {
		last := all[end-1]
		raw, _ := json.Marshal(sessionHistoryCursor{Time: last.LastActive, ID: last.ID})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
		if cursor == "" {
			for _, item := range all[end:] {
				if item.State == "running" || item.State == "stopping" {
					page.Active = append(page.Active, item)
				}
			}
		}
	}
	return page, nil
}

// HistoryIDsOwner captures every matching root, independently of GUI paging.
// Internal workers and conversations belonging to apps are never widened into
// the shell's bulk-delete request.
func (s *Service) HistoryIDsOwner(owner AgentOwner) ([]string, error) {
	if !validAgentOwner(owner) {
		return nil, &Error{Code: "invalid", Detail: "invalid agent owner"}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := []string{}
	for id, conv := range s.sessions {
		if conv.meta.Internal == nil && metaAgentOwner(conv.meta) == owner && !s.deleted[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}
