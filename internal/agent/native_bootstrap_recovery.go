// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

const codexBootstrapSizeError = "Codex app-server turn/start: app-server error -32602: Input exceeds the maximum length of 1048576 characters."

// These older host-side intake failures happened before a parent call was
// admitted to its archive, so a clean native binding still belongs to the
// preceding delivered turn. A provider's arbitrary size error is not proof of
// non-delivery: require the exact canonical host error and no dispatch/effects.
func nativeCodexIntakeRejectedBeforeDispatch(turn Turn) bool {
	if turn.Provider != "cli:codex" || turn.State != "failed" || turn.Cause != "provider_error" && turn.Cause != "native_unsubmitted" ||
		turn.CompletionID != "" || len(turn.Steps) != 0 || len(turn.Steering) != 0 || len(turn.Questions) != 0 ||
		turn.QuestionReply != nil || turn.FallbackSwitch != nil || turn.QuotaWait != nil || len(turn.LoopRecoveries) != 0 ||
		turn.Output != "" || turn.Draft != "" || turn.PendingReply != "" || turn.FinishReason != "" || turn.ReportedModel != "" || turn.Usage != nil {
		return false
	}
	var characters, limit int
	if n, err := fmt.Sscanf(turn.Error, "codex_input_too_large: input=%d limit=%d", &characters, &limit); err != nil || n != 2 ||
		limit != inference.CodexIntakeCharacters || characters <= limit {
		return false
	}
	return turn.Error == (&inference.CodexIntakeError{Characters: characters, Limit: limit}).Error()
}

// Older hosts retired a healthy Codex thread on a stop before parent dispatch
// or a restart while waiting on a host-owned question.
// Its replacement could then reject the full transcript at turn/start. Recover
// only that recorded thread, with sealed evidence for every intervening call;
// never choose a native session by recency or reinterpret an ambiguous failure.
type nativeRecoveryCall struct {
	Input struct {
		SessionID    string           `json:"session_id"`
		TurnID       string           `json:"turn_id"`
		TurnNumber   uint64           `json:"turn_number"`
		Provider     string           `json:"provider"`
		Model        string           `json:"model"`
		System       string           `json:"system"`
		ManagedTools bool             `json:"managed_tools"`
		Context      *ContextAssembly `json:"context"`
	}
	Terminal struct {
		Error             string                         `json:"error"`
		OutputField       string                         `json:"output_field"`
		Native            *inference.NativeSessionResult `json:"native"`
		ReasoningObserved bool                           `json:"reasoning_observed"`
	}
	Final string
}

func (s *Service) nativeRecoveryArchive(sessionID string, turn Turn) *nativeRecoveryCall {
	info, err := s.archive.stat(sessionID, turn.CompletionID)
	if err != nil || info.Size() > 64<<20 {
		return nil
	}
	prefix, err := s.archive.Recover(sessionID, turn.CompletionID)
	if err != nil || !prefix.Sealed || prefix.UnknownTail {
		return nil
	}
	file, err := s.archive.openPrefix(prefix, "input")
	if err != nil {
		return nil
	}
	defer file.Close()
	fields := map[string]*strings.Builder{"input": {}, "terminal": {}, "final": {}}
	reader := bufio.NewReaderSize(io.NewSectionReader(file, 0, prefix.Bytes), archiveRecordBytes)
	for consumed := int64(0); consumed < prefix.Bytes; {
		record, size, err := archiveLine(reader)
		if err != nil {
			return nil
		}
		consumed += size
		if target := fields[record.Field]; record.Kind == "text" && target != nil {
			if target.Len()+len(record.Text) > 32<<20 {
				return nil
			}
			target.WriteString(record.Text)
		}
	}
	var call nativeRecoveryCall
	if json.Unmarshal([]byte(fields["input"].String()), &call.Input) != nil || json.Unmarshal([]byte(fields["terminal"].String()), &call.Terminal) != nil ||
		call.Input.SessionID != sessionID || call.Input.TurnID != turn.ID || call.Input.TurnNumber != turn.Number ||
		call.Input.Provider != turn.Provider || call.Input.Model != turn.Model || !call.Input.ManagedTools ||
		call.Input.Context == nil || call.Input.Context.Native == nil || call.Terminal.Native == nil ||
		!canonicalNativeID(call.Terminal.Native.ID) {
		return nil
	}
	call.Final = fields["final"].String()
	return &call
}

func bootstrapRejectedBeforeGeneration(turn Turn) bool {
	if turn.State != "failed" || turn.Cause != "provider_error" || turn.CompletionID == "" || turn.Output != "" ||
		len(turn.Steps) != 0 || len(turn.Steering) != 0 || len(turn.Questions) != 0 || turn.PendingReply != "" || turn.FallbackSwitch != nil {
		return false
	}
	if turn.Provider == "cli:codex" {
		return turn.Error == codexBootstrapSizeError && turn.Draft == ""
	}
	// A user may have tried Claude after the rejected Codex bootstrap. This
	// exact startup rejection has no model output or host tool effects either.
	const claudePrefix = "Claude Code: stream/native-result: "
	return turn.Provider == "cli:claude" && strings.HasPrefix(turn.Error, claudePrefix+"Prompt is too long") &&
		strings.Contains(turn.Error, "A single-exchange conversation cannot be compacted;") && turn.Draft == strings.TrimPrefix(turn.Error, claudePrefix)
}

// The final model response finished before the host started waiting for this
// local question. Its saved answer/interruption proves the host outcome; the
// sealed call below must independently prove that the native response matches.
func nativeInterruptedQuestionReply(turn Turn) (string, bool) {
	if !nativeInterruptedTurn(&turn) || len(turn.Steps) == 0 || turn.CompletionID == "" ||
		turn.Output != "" || turn.Draft != "" || turn.PendingReply != "" || turn.FallbackSwitch != nil {
		return "", false
	}
	last := turn.Steps[len(turn.Steps)-1]
	if last.CompletionID != turn.CompletionID || last.Reply == "" {
		return "", false
	}
	_, ok := recoverQuestionStep(turn, last)
	return last.Reply, ok
}

// Call only for an owned Codex conversation, at a fresh turn boundary. The
// returned copy is persisted by completeNative's normal pre-dispatch commit.
func (s *Service) recoverRejectedCodexBootstrap(sessionID string, binding *nativeBinding, current Turn, history []Turn, durable uint64, queue messageQueue, fingerprint nativeFingerprint, cwd string) (*nativeBinding, []Turn) {
	if current.Provider != "cli:codex" || binding == nil || binding.Kind != "codex" || binding.State != nativeStateSuspect || binding.CWD != cwd ||
		binding.Fingerprint != fingerprint || current.Number < 3 || current.Number-1 > uint64(len(history)) {
		return nil, nil
	}
	var gap []Turn
	rejected, stopped := false, false
	for index := int(current.Number) - 2; index >= 0 && len(gap) < 32; index-- {
		turn := history[index]
		if turn.Number != uint64(index+1) || turn.Revision == 0 || turn.Revision > durable || nativeInputUncertain(queue, turn.ID) {
			return nil, nil
		}
		if nativeInterruptedTurn(&turn) && turn.Provider == current.Provider && turn.CompletionID == "" && len(turn.Steps) == 0 &&
			len(turn.Steering) == 0 && len(turn.Questions) == 0 && turn.Draft == "" && turn.Output == "" && turn.PendingReply == "" && turn.FallbackSwitch == nil {
			stopped = true
			gap = append([]Turn{turn}, gap...)
			continue
		}
		if bootstrapRejectedBeforeGeneration(turn) {
			call := s.nativeRecoveryArchive(sessionID, turn)
			if call == nil || call.Terminal.Error != turn.Error || call.Terminal.ReasoningObserved ||
				call.Input.Context.Native.Action != inference.NativeActionCreate || call.Terminal.Native.Action != inference.NativeActionCreate ||
				call.Terminal.Native.Reseeded {
				return nil, nil
			}
			rejected = rejected || turn.Provider == "cli:codex"
			gap = append([]Turn{turn}, gap...)
			continue
		}
		questionReply, questionBoundary := nativeInterruptedQuestionReply(turn)
		if !rejected || turn.Provider != current.Provider || !questionBoundary && (!stopped || turn.State != "completed" && turn.State != "incomplete") {
			return nil, nil
		}
		call := s.nativeRecoveryArchive(sessionID, turn)
		final, retirement := turn.Output, "continuity"
		if questionBoundary {
			final, retirement = questionReply, "suspect"
		}
		if call == nil || call.Input.Context.Native.Kind != "codex" || call.Terminal.Error != "" || !call.Terminal.Native.ExitedCleanly || call.Terminal.OutputField != "final" || call.Final != final {
			return nil, nil
		}
		var target *EditTarget
		if call.Input.Context.EditTarget != nil {
			target = &call.Input.Context.EditTarget.EditTarget
		}
		archivedTurn := turn
		archivedTurn.Context = call.Input.Context
		if nativeFingerprintFor(true, archivedTurn, call.Input.System, target) != fingerprint {
			return nil, nil
		}
		for _, retired := range binding.Retired {
			if retired.NativeID != call.Terminal.Native.ID || retired.Reason != retirement || retired.Generation != call.Input.Context.Native.Generation {
				continue
			}
			restored := cloneNativeBinding(*binding)
			restored.retire("rejected_bootstrap", time.Now().UTC())
			restored.Generation++
			restored.NativeID, restored.State, restored.PendingTurnID = retired.NativeID, nativeStateClean, ""
			// ReconcileAfter recovers the gap of the original thread instead.
			restored.Recovery, restored.Carried = nil, nil
			restored.MemoryActive = true // Restore current preferences even if the old thread retained enabled memory rules.
			restored.Delivered = &nativeDelivered{TurnID: turn.ID, TurnNumber: turn.Number, Final: true, LastCallID: turn.CompletionID, HostStateSHA256: nativeTurnDigest(turn)}
			restored.ReconcileAfter = turn.Number
			if questionBoundary {
				restored.State, restored.Delivered.Final = nativeStateInterrupted, false
				gap = append([]Turn{turn}, gap...)
			}
			return &restored, gap
		}
		return nil, nil
	}
	return nil, nil
}
