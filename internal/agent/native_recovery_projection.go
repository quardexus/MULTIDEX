// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import "github.com/quardexus/multidex/internal/inference"

// A transport projection can cite only an unchanged durable journal. Pin the
// whole terminal prefix used by history.read in the next turn, including any
// host-rejected turns between this interrupted turn and that next turn.
func (s *Service) nativeRecoveryDurableSource(sessionID string, turn Turn) historyRef {
	conv, err := s.lookup(sessionID)
	if err != nil {
		return historyRef{}
	}
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.storageError != "" || conv.legacy != nil || turn.Number == 0 || turn.Number > uint64(len(conv.turns)) || turn.Revision == 0 || turn.Revision > conv.durable {
		return historyRef{}
	}
	var through uint64
	for _, saved := range conv.turns {
		if saved.Number != through+1 || saved.State == "running" || saved.Revision == 0 || saved.Revision > conv.durable {
			break
		}
		through = saved.Number
	}
	if turn.Number > through || nativeTurnDigest(conv.turns[turn.Number-1]) != nativeTurnDigest(turn) {
		return historyRef{}
	}
	return historyRef{Version: historyRefVersion, Session: sessionID, Through: through, Turn: turn.Number, TurnID: turn.ID, TurnRevision: turn.Revision}
}

// projectNativeRecoveryReceipts shortens settled receipts at the places where the
// assembler puts them, never by a text prefix, so that a user's text which looks
// like a receipt is not taken for host data. The caller serializes and measures
// the complete recovery envelope afterwards.
func projectNativeRecoveryReceipts(messages []inference.Message, turn Turn, base historyRef) {
	var placed []placedMessage
	assembled := appendHistoricalTurnInput(nil, turn, nil, turnUserMessage(turn), &placed)
	if len(assembled) != len(messages) {
		return
	}
	for _, place := range placed {
		if place.step < 0 || !place.receipt || len(messages[place.index].Attachments) != 0 {
			continue
		}
		step := turn.Steps[place.step]
		if !codexStepSettled(step, base.TurnRevision) {
			continue
		}
		source := codexHistorySource(base, "step_receipt", "step:"+step.ID+":receipt", &step)
		if compact := codexHistoricalReceipt(step, source); len(compact) < len(messages[place.index].Content) {
			messages[place.index].Content = compact
		}
	}
}
