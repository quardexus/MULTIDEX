// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"strings"

	"github.com/quardexus/multidex/internal/inference"
)

// An imported binding has no local predecessor before its first turn. After
// that, normal delivery and interruption checks apply. Host/model changes are
// delivered as new integration instructions instead of rotating the external
// conversation or replacing its original system prompt.
func importedResumeBlocker(origin *nativeImportOrigin, binding *nativeBinding, cursor *nativeCursor, turn Turn, previous *Turn, fingerprint nativeFingerprint) string {
	if binding == nil {
		return "missing_binding"
	}
	if binding.NativeID != origin.Descriptor.Ref.ID {
		return "identity"
	}
	if binding.CWD != origin.Descriptor.Cwd {
		return "workspace"
	}
	if binding.Kind != strings.TrimPrefix(origin.Provider, "cli:") {
		return "provider"
	}
	// A pristine binding is positive non-delivery evidence, even when an
	// earlier local turn was stopped before dispatch. Every native call writes
	// pending + a full fingerprint first; an interrupted used binding cannot
	// accidentally match this initial boundary.
	if cursor == nil && binding.Generation == 1 && binding.State == nativeStateClean && binding.Delivered == nil && binding.PendingTurnID == "" &&
		len(binding.Retired) == 0 && binding.Fingerprint == (nativeFingerprint{Protocol: nativeProtocol}) {
		return ""
	}
	compatible := cloneNativeBinding(*binding)
	compatible.Fingerprint = fingerprint
	return nativeResumeBlocker(&compatible, cursor, turn, previous, fingerprint, origin.Descriptor.Cwd)
}

// importedGap returns the turns that a connected conversation may have missed.
// Another session never takes its place, so after a failed call it goes on with a
// note on each of them. ok is false when the saved boundary is not in the local
// history: then nobody knows what is missing.
func importedGap(binding *nativeBinding, current Turn, history []Turn) (turns []Turn, ok bool) {
	next := uint64(1)
	if last := binding.Delivered; last != nil {
		if last.TurnNumber == 0 || last.TurnNumber > uint64(len(history)) {
			return nil, false
		}
		turn := history[last.TurnNumber-1]
		if turn.Number != last.TurnNumber || turn.ID != last.TurnID {
			return nil, false
		}
		if next = turn.Number; last.Final && last.HostStateSHA256 == nativeTurnDigest(turn) {
			next++
		}
	}
	for _, ref := range binding.Carried {
		next = min(next, ref.TurnNumber)
	}
	if next == 0 || current.Number == 0 || current.Number > uint64(len(history)) {
		return nil, false
	}
	for ; next < current.Number; next++ {
		turn := history[next-1]
		if turn.Number != next {
			return nil, false
		}
		turns = append(turns, turn)
	}
	return turns, true
}

func importedNativeIntegration(system string) inference.Message {
	return inference.Message{Role: "user", Content: "This existing conversation is now being continued through Multidex. Keep the conversation's existing history and native instructions. The following instructions describe the current Multidex integration and available host tools for new work; they do not describe past actions or replace earlier user requests:\n" + system}
}
