// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

// ScheduleRunTurn returns only the receipt-backed text and lifecycle of one
// scheduled request. It does not page, replay or activate its conversation and
// deliberately excludes tool payloads, attachments and question answers.
func (s *Service) ScheduleRunTurn(session, requestID string) (Turn, bool, error) {
	conv, err := s.lookup(session)
	if err != nil {
		return Turn{}, false, err
	}
	s.load(conv)
	if s.sessionDeleted(session) {
		return Turn{}, false, &Error{Code: "not_found", Detail: "conversation not found"}
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	for _, turn := range conv.turns {
		request, found := acceptedTurnRequest(turn, requestID)
		if !found {
			continue
		}
		out := Turn{ID: turn.ID, RequestID: requestID, State: turn.State, Cause: turn.Cause,
			Provider: turn.Provider, Model: turn.Model, Effort: turn.Effort, AcceptedAt: turn.AcceptedAt,
			Revision: turn.Revision}
		out.Text, out.TextTruncated = clipUTF8(request.Text, 16<<10)
		out.Output, out.OutputTruncated = clipUTF8(turn.Output, 16<<10)
		// The HTTP projection clips this separately and marks error truncation.
		out.Error = turn.Error
		if turn.FinishedAt != nil {
			finished := *turn.FinishedAt
			out.FinishedAt = &finished
		}
		return out, conv.durable >= turn.Revision, nil
	}
	if conv.storageError != "" {
		return Turn{}, false, &Error{Code: "storage", Detail: conv.storageError}
	}
	return Turn{}, false, &Error{Code: "not_found", Detail: "scheduled request not found"}
}
