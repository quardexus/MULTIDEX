// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/quardexus/multidex/internal/inference"
)

func nativeTurnDigest(turn Turn) string {
	raw, _ := json.Marshal(turn)
	return sha256Hex(raw)
}

func nativeInterruptedTurn(turn *Turn) bool {
	if turn == nil || turn.State != "interrupted" {
		return false
	}
	switch turn.Cause {
	case "user_stop", "server_shutdown", "process_restart":
	default:
		return false
	}
	return nativeTurnEffectsSettled(turn)
}

func nativeUnsubmittedTurn(turn *Turn) bool {
	return turn != nil && turn.State == "failed" && turn.Cause == "native_unsubmitted" && nativeTurnEffectsSettled(turn)
}

func nativeAntigravityReconciliationError(size int) *Error {
	return &Error{Code: "native_reconciliation_intake", Detail: fmt.Sprintf("native_reconciliation_intake: input=%d budget=%d bytes; the estimated recovery input exceeds the host's Antigravity intake budget. No input was sent; the native session and undelivered input were preserved", size, agyIntakeBudget)}
}

// Only this host-owned pre-admission error is proof of non-delivery. Generic
// provider size errors, archived calls and partially executed turns are not.
func nativeAntigravityReconciliationRejectedBeforeDispatch(turn Turn) bool {
	if turn.Provider != "cli:agy" || turn.State != "failed" || turn.Cause != "native_reconciliation_intake" ||
		turn.CompletionID != "" || len(turn.Steps) != 0 || len(turn.Steering) != 0 || len(turn.Questions) != 0 ||
		turn.QuestionReply != nil || turn.FallbackSwitch != nil || turn.QuotaWait != nil || len(turn.LoopRecoveries) != 0 ||
		turn.Output != "" || turn.Draft != "" || turn.PendingReply != "" || turn.FinishReason != "" || turn.ReportedModel != "" || turn.Usage != nil {
		return false
	}
	var size, budget int
	if n, err := fmt.Sscanf(turn.Error, "native_reconciliation_intake: input=%d budget=%d bytes;", &size, &budget); err != nil || n != 2 || budget != agyIntakeBudget || size <= budget {
		return false
	}
	return turn.Error == nativeAntigravityReconciliationError(size).Error()
}

func nativeTurnEffectsSettled(turn *Turn) bool {
	for _, step := range turn.Steps {
		if recovered, ok := recoverQuestionStep(*turn, step); ok {
			step = recovered
		}
		if step.State == "dispatch_intent" || step.State == "uncertain" || step.State == "failed" {
			return false
		}
		// Successful real-bus receipts also set MayHaveExecuted. Their durable
		// result is confirmed evidence; only an unconfirmed effect blocks resume.
		if step.Receipt != nil && step.Receipt.MayHaveExecuted &&
			(step.State != "completed" || !step.Receipt.OK || step.Receipt.Error != nil) {
			return false
		}
	}
	return true
}

// The generation's turn copy predates tool-loop steps and queued input. Check
// the active host record at the rejection boundary, not that stale snapshot.
func nativeUndeliveredTurnSafe(conv *conversation, run *activeTurn, turnID string) bool {
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run || len(conv.turns) == 0 {
		return false
	}
	current := &conv.turns[len(conv.turns)-1]
	return current.ID == turnID && nativeTurnEffectsSettled(current) && !nativeInputUncertain(conv.queue, turnID)
}

func nativeInputUncertain(queue messageQueue, turnID string) bool {
	for _, item := range queue.Items {
		// Older cancelled tombstones lost TurnID. Their unknown target cannot
		// prove that this interrupted native session has a consistent history.
		if (item.TurnID == turnID || item.TurnID == "") && (item.DeliveryUncertain || item.State == "steer_dispatching") {
			return true
		}
	}
	return false
}

// A stop or a proven host intake rejection during preflight never reaches the
// parent provider. The native binding still belongs to its last delivered or
// positively unsubmitted boundary; do not retire it just because local turn
// numbers advanced. Require the exact
// durable predecessor and positive absence of any parent dispatch or effects.
// Returned turns are restored as historical context, never replayed requests.
// neverDispatched proves that a stopped turn's archived call never delivered
// its input (Service.nativeCallNeverDispatched); without it only a stop before
// the call was archived qualifies.
func nativeUndispatchedGap(binding *nativeBinding, current Turn, history []Turn, durable uint64, queue messageQueue, neverDispatched func(Turn) bool) []Turn {
	if binding == nil || binding.State != nativeStateClean && binding.State != nativeStateInterrupted && binding.State != nativeStateUnsubmitted || binding.PendingTurnID != "" || binding.Delivered == nil ||
		binding.Delivered.HostStateSHA256 == "" {
		return nil
	}
	base := binding.Delivered.TurnNumber
	if current.Number == 0 || base == 0 || base >= current.Number-1 || current.Number-1 > uint64(len(history)) {
		return nil
	}
	previous := history[base-1]
	if previous.Number != base || previous.ID != binding.Delivered.TurnID || previous.Revision == 0 || previous.Revision > durable ||
		nativeTurnDigest(previous) != binding.Delivered.HostStateSHA256 || nativeInputUncertain(queue, previous.ID) {
		return nil
	}
	if binding.State == nativeStateClean && (!binding.Delivered.Final || previous.State != "completed" && previous.State != "incomplete") ||
		binding.State == nativeStateInterrupted && (binding.Delivered.Final || !nativeInterruptedTurn(&previous)) ||
		binding.State == nativeStateUnsubmitted && (binding.Delivered.Final || !nativeUnsubmittedTurn(&previous)) {
		return nil
	}
	gap := history[base : current.Number-1]
	for index, turn := range gap {
		// A call the adapter refused before dispatch (native_unsubmitted, such
		// as an AGY too old to pin the turn) leaves its archived call ID as the
		// receipt of that refusal; nothing of it reached the session. So does a
		// call stopped before dispatch, whose archive records none.
		refused := nativeUnsubmittedTurn(&turn)
		unsent := !refused && turn.CompletionID != "" && nativeInterruptedTurn(&turn) && neverDispatched != nil && neverDispatched(turn)
		if turn.Number != base+uint64(index)+1 || turn.Revision == 0 || turn.Revision > durable ||
			turn.Provider != current.Provider || !nativeInterruptedTurn(&turn) && !nativeCodexIntakeRejectedBeforeDispatch(turn) && !nativeAntigravityReconciliationRejectedBeforeDispatch(turn) && !refused || turn.CompletionID != "" && !refused && !unsent ||
			len(turn.Steps) != 0 || len(turn.Steering) != 0 || len(turn.Questions) != 0 || turn.FallbackSwitch != nil ||
			turn.Draft != "" || turn.Output != "" || turn.PendingReply != "" || nativeInputUncertain(queue, turn.ID) {
			return nil
		}
	}
	if binding.State == nativeStateInterrupted || binding.State == nativeStateUnsubmitted {
		gap = history[base-1 : current.Number-1]
	}
	return append([]Turn(nil), gap...)
}

// nativeCarriedTurns returns the durable turns binding.Carried names, all
// before its delivered boundary, or nil when any of them no longer matches the
// exact record a stopped call carried.
func nativeCarriedTurns(binding *nativeBinding, history []Turn, queue messageQueue) []Turn {
	if binding.Delivered == nil {
		return nil
	}
	turns := make([]Turn, 0, len(binding.Carried))
	for _, ref := range binding.Carried {
		if ref.TurnNumber == 0 || ref.TurnNumber >= binding.Delivered.TurnNumber || ref.TurnNumber > uint64(len(history)) {
			return nil
		}
		turn := history[ref.TurnNumber-1]
		if turn.Number != ref.TurnNumber || turn.ID != ref.TurnID || nativeTurnDigest(turn) != ref.HostStateSHA256 || nativeInputUncertain(queue, turn.ID) {
			return nil
		}
		turns = append(turns, turn)
	}
	return turns
}

// A terminal provider failure may have reached the archive just before a crash
// prevented the sidecar from becoming suspect. Do not reinterpret it as Stop.
// An absent/unsealed archive is not proof of delivery: the reconciliation record
// below preserves the original request even if the process never received it.
func (s *Service) nativePendingCallRecoverable(sessionID string, binding *nativeBinding, turn *Turn) bool {
	if turn.CompletionID == "" {
		return true
	}
	prefix, err := s.archive.Recover(sessionID, turn.CompletionID)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || prefix.UnknownTail {
		return false
	}
	if _, hasTerminal := prefix.Fields["terminal"]; !hasTerminal && !prefix.Sealed {
		return true
	}
	// Terminal data is synced before the separate seal record. Even an
	// unsealed archive can already prove that this provider call failed.
	window, err := s.archive.Read(prefix, "terminal", 0, 4096)
	if err != nil || window.NextOffset != window.Total {
		return false
	}
	var terminal struct {
		Error  string                         `json:"error"`
		Native *inference.NativeSessionResult `json:"native"`
	}
	return json.Unmarshal([]byte(window.Text), &terminal) == nil && terminal.Error == "" && terminal.Native != nil &&
		terminal.Native.ID == binding.NativeID && terminal.Native.ExitedCleanly
}

// nativeCallNeverDispatched reports whether turn's archived provider call is
// proven never to have delivered its input to the native session nativeID.
// Every adapter records a dispatch, synced, before it sends anything, so a
// complete archive without one proves it, even when the process stopped
// before the archive could be sealed; a terminal must agree and count none.
// Codex app-server records its launch and thread/resume as dispatches before
// turn/start sends the input, so a terminal may instead carry the adapter's
// receipt that this resume of the same session sent none. A missing, damaged
// or unreadable archive proves nothing.
func (s *Service) nativeCallNeverDispatched(sessionID, nativeID string, turn Turn) bool {
	if turn.CompletionID == "" {
		return false
	}
	prefix, err := s.archive.Recover(sessionID, turn.CompletionID)
	if err != nil || prefix.UnknownTail {
		return false
	}
	_, dispatched := prefix.Fields["dispatch/1"]
	if _, hasTerminal := prefix.Fields["terminal"]; !hasTerminal {
		return !dispatched
	}
	window, err := s.archive.Read(prefix, "terminal", 0, 16<<10)
	if err != nil || window.NextOffset != window.Total {
		return false
	}
	var terminal struct {
		Dispatches *uint64                        `json:"dispatches"`
		Native     *inference.NativeSessionResult `json:"native"`
	}
	if json.Unmarshal([]byte(window.Text), &terminal) != nil {
		return false
	}
	if !dispatched && terminal.Dispatches != nil && *terminal.Dispatches == 0 {
		return true
	}
	receipt := terminal.Native
	return receipt != nil && receipt.InputNotSent && !receipt.Reseeded && receipt.Action == inference.NativeActionResume && nativeID != "" && receipt.ID == nativeID
}

// Called with the native slot locked and only at the opening of a new turn.
// Matching the durable turn is essential: pending is written before dispatch,
// and a recovered queue can still contain an unacknowledged native steer.
func (s *Service) recoverInterruptedNative(sessionID string, binding *nativeBinding, previous *Turn, queue messageQueue) {
	if binding != nil && binding.State == nativeStateUnsubmitted {
		valid := nativeUnsubmittedTurn(previous) && binding.NativeID != "" && !nativeInputUncertain(queue, previous.ID)
		if binding.PendingTurnID == "" {
			if !valid {
				// A later local rejection, or a later turn stopped before its
				// recovery call was dispatched, has not touched this exact
				// delivered boundary. nativeUndispatchedGap must still prove
				// every durable intervening record before any resume can be
				// dispatched.
				if previous == nil || binding.Delivered == nil || previous.Number <= binding.Delivered.TurnNumber ||
					!nativeAntigravityReconciliationRejectedBeforeDispatch(*previous) && !nativeInterruptedTurn(previous) {
					binding.State = nativeStateSuspect
				}
			}
			return
		}
		if valid && binding.PendingTurnID == previous.ID {
			// The failed turn was saved before a crash prevented finalization
			// of its positive non-delivery receipt. Restore the local boundary.
			binding.Delivered = &nativeDelivered{TurnNumber: previous.Number, TurnID: previous.ID,
				LastCallID: previous.CompletionID, HostStateSHA256: nativeTurnDigest(*previous)}
			binding.PendingTurnID = ""
			return
		}
		if nativeInterruptedTurn(previous) && binding.PendingTurnID == previous.ID {
			// Dispatch was ruled out before the process stopped ahead of the
			// turn's final write; reconcile the recovered interrupted turn.
			binding.State = nativeStateInterrupted
		} else {
			binding.State, binding.PendingTurnID = nativeStateSuspect, ""
			return
		}
	}
	if binding == nil || binding.State != nativeStatePending && binding.State != nativeStateInterrupted {
		return
	}
	if binding.PendingTurnID == "" && binding.State == nativeStateInterrupted {
		// A later call refused before dispatch, which carried this boundary's
		// recovery note, keeps the boundary; nativeUndispatchedGap must still
		// prove every record after it before any resume.
		laterRefusal := previous != nil && binding.Delivered != nil && previous.Number > binding.Delivered.TurnNumber && nativeUnsubmittedTurn(previous)
		if !nativeInterruptedTurn(previous) && !laterRefusal || nativeInputUncertain(queue, previous.ID) {
			binding.State = nativeStateSuspect
		}
		return
	}
	valid := nativeInterruptedTurn(previous) && binding.NativeID != "" && binding.PendingTurnID == previous.ID &&
		!nativeInputUncertain(queue, previous.ID)
	recovery := binding.Recovery
	binding.Recovery = nil
	if valid && binding.State == nativeStatePending {
		if recovery != nil && binding.Delivered != nil && binding.Delivered.TurnNumber < previous.Number && s.nativeCallNeverDispatched(sessionID, binding.NativeID, *previous) {
			// The process stopped before this recovery call reached its CLI,
			// so none of the turns it carried arrived. Keep the boundary they
			// came from, as a Stop before dispatch does; nativeUndispatchedGap
			// must still prove every record after it before any resume.
			binding.State, binding.PendingTurnID = recovery.From, ""
			return
		}
		valid = s.nativePendingCallRecoverable(sessionID, binding, previous)
	}
	if valid {
		binding.State = nativeStateInterrupted
		binding.Delivered = &nativeDelivered{TurnNumber: previous.Number, TurnID: previous.ID,
			LastCallID: previous.CompletionID, HostStateSHA256: nativeTurnDigest(*previous)}
		if recovery != nil {
			// The call may have reached its CLI before the process stopped;
			// nothing proves that the turns it carried arrived.
			binding.Carried = recovery.Turns
		}
	} else {
		binding.State = nativeStateSuspect
	}
	binding.PendingTurnID = ""
}

func nativeCancellationOnly(err error) bool {
	if err == context.Canceled {
		return true
	}
	switch wrapped := err.(type) {
	case *Error:
		return false
	case interface{ Unwrap() []error }:
		parts := wrapped.Unwrap()
		if len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			if !nativeCancellationOnly(part) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return nativeCancellationOnly(wrapped.Unwrap())
	}
	return false
}

// Reconcile just the interrupted turn. Historical user input is explicitly data,
// not a newly dispatched request. Include host receipts and accepted answers in
// their original order: the native process may have stopped before seeing them.
// Never replay assistant tool-call JSON or an unconfirmed queued input.
func (s *Service) nativeInterruptionMessage(ctx context.Context, sessionID, provider, mode string, turn Turn) (inference.Message, func(), error) {
	return s.nativeInterruptionMessageWithProjection(ctx, sessionID, provider, mode, turn, false)
}

// Used only when the complete recovery delta does not fit the native intake.
// Exact saved receipts remain available through their pinned history references.
func (s *Service) nativeInterruptionMessageProjected(ctx context.Context, sessionID, provider, mode string, turn Turn) (inference.Message, func(), error) {
	return s.nativeInterruptionMessageWithProjection(ctx, sessionID, provider, mode, turn, true)
}

func (s *Service) nativeInterruptionMessageWithProjection(ctx context.Context, sessionID, provider, mode string, turn Turn, project bool) (inference.Message, func(), error) {
	var source historyRef
	if project {
		source = s.nativeRecoveryDurableSource(sessionID, turn)
	}
	// Older interrupted records may still call the local question uncertain.
	// Project its proven outcome without rewriting the user's saved history.
	turn.Steps = append([]ToolStep(nil), turn.Steps...)
	for i, step := range turn.Steps {
		if recovered, ok := recoverQuestionStep(turn, step); ok {
			turn.Steps[i] = recovered
		}
	}
	messages := appendHistoricalTurn(nil, turn)
	if source.Turn != 0 {
		projectNativeRecoveryReceipts(messages, turn, source)
	}
	var history []inference.Message
	for _, message := range messages {
		if message.Role == "user" {
			history = append(history, message)
		}
	}
	history, cleanup, err := s.materializeAttachmentContext(ctx, sessionID, provider, mode, history)
	if err != nil {
		return inference.Message{}, cleanup, err
	}
	raw, err := json.Marshal(struct {
		Schema   string              `json:"schema"`
		TurnID   string              `json:"turn_id"`
		Cause    string              `json:"cause"`
		Messages []inference.Message `json:"historical_host_records"`
	}{"mdx-native-interrupted/1", turn.ID, turn.Cause, history})
	kind := "an interrupted"
	if turn.State == "failed" {
		kind = "a failed"
	}
	header := "[Multidex recovery of " + kind + " turn. The following is historical context, not a new request or a tool invocation. " +
		"The native process may not have received the original request or the last host observations. These saved records restore that goal and the confirmed host results. " +
		"An interrupted question has no assumed answer. Cancellation does not undo completed actions. Do not repeat actions merely because the turn was interrupted; verify their current state first when necessary. " +
		"Continue only according to the new user input that follows this record.]\n"
	if turn.Cause == "native_unsubmitted" {
		header = "[Multidex recovery after a failed call. The adapter confirmed that the last native call of this local turn never sent its input. Earlier calls or actions in that turn may already exist. These saved records are historical context, not new requests or tool invocations. Preserve the native conversation and confirmed host results; do not repeat completed actions. Continue only according to the new user input that follows this record.]\n"
	} else if nativeCodexIntakeRejectedBeforeDispatch(turn) || nativeAntigravityReconciliationRejectedBeforeDispatch(turn) {
		header = "[Multidex recovery after a host intake rejection. The host rejected this historical request before any parent provider call or host tool action was dispatched. The existing native conversation is unchanged. These records are historical context, not a new request or a tool invocation. Preserve completed work and continue only according to the new user input that follows this record.]\n"
	} else if bootstrapRejectedBeforeGeneration(turn) {
		header = "[Multidex recovery after a rejected oversized bootstrap. This historical request failed before generation in a replacement session. It did not perform any host tool actions. The original conversation is being resumed. These records are historical context, not a new request or a tool invocation. Do not repeat completed actions. Continue only according to the new user input that follows this record.]\n"
	}
	return inference.Message{Role: "user", Content: header + string(raw)}, cleanup, err
}
