// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "encoding/json"

// HistoryScopeForTurn derives the read scope from an owned turn, never from a
// model-supplied ordinal. An empty anchor inspects all durable terminal turns.
// Callers paginating across new turns should retain an explicit turn anchor.
func (s *Service) HistoryScopeForTurn(id, turnID string) (HistoryScope, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return HistoryScope{}, err
	}
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.storageError != "" {
		return HistoryScope{}, &Error{Code: "storage", Detail: conv.storageError}
	}
	var scope HistoryScope
	for _, turn := range conv.turns {
		if turnID != "" && turn.ID == turnID {
			if turn.Context != nil {
				return turn.Context.Scope, nil
			}
			if turn.Number > 0 {
				scope.ThroughTurn = turn.Number - 1
			}
			return scope, nil
		}
		if turnID == "" && turn.State != "running" && turn.Revision <= conv.durable {
			scope.ThroughTurn = turn.Number
		}
	}
	if turnID != "" {
		return HistoryScope{}, &Error{Code: "not_found", Detail: "history anchor turn not found"}
	}
	return scope, nil
}

func (s *Service) callHistoryTool(scope CallScope, name string, raw json.RawMessage) (json.RawMessage, error) {
	history, err := s.HistoryScopeForTurn(scope.SessionID, scope.TurnID)
	if err != nil {
		return nil, err
	}
	if name == "history.search" {
		var args struct {
			Query  string `json:"query"`
			Cursor string `json:"cursor"`
			Limit  int    `json:"limit"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, err
		}
		result, err := s.searchVisibleHistory(scope.SessionID, history, args.Query, args.Cursor, args.Limit)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	}
	var args struct {
		Ref    string `json:"ref"`
		Offset int64  `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	result, err := s.readVisibleHistory(scope.SessionID, history, args.Ref, args.Offset, args.Limit)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}
