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

// Walk typed assembler positions, never text prefixes, so user text that looks
// like a receipt cannot be mistaken for host data. This is a single linear pass;
// the caller serializes and measures the complete recovery envelope afterwards.
func projectNativeRecoveryReceipts(messages []inference.Message, turn Turn, base historyRef) {
	index := 1 + len(appendSteeringAt(nil, turn, 0))
	for stepIndex, step := range turn.Steps {
		if step.Request != nil {
			observation := index + 1
			if step.Request.Name != "user.ask" && step.Revision != 0 && step.Revision <= base.TurnRevision &&
				step.State == "completed" && step.Receipt != nil && step.Receipt.OK && step.Receipt.Error == nil &&
				observation < len(messages) && len(messages[observation].Attachments) == 0 {
				source := codexHistorySource(base, "step_receipt", "step:"+step.ID+":receipt", &step)
				compact := codexHistoricalReceipt(step, source)
				if len(compact) < len(messages[observation].Content) {
					messages[observation].Content = compact
				}
			}
			index += 2
		}
		index += len(appendSteeringAt(nil, turn, stepIndex+1))
	}
}
