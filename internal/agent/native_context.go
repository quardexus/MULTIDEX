// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/quardexus/multidex/internal/inference"
)

// A public conversation on Claude Code, Codex CLI, Cursor or Antigravity continues the
// CLI's own session. The first call of a session sends the whole working
// context once (a bootstrap); every later call appends only what the session
// has not seen: the turn's user text and evidence, or a tool observation. The
// working context stays the full logical input of every call; the native
// binding decides what actually travels. Resume archives keep the prepared
// delta and a logical-history digest instead of another complete history copy.
// Anything that could make the session
// disagree with the visible history (a failed turn, a changed model or context
// basis, an edited history) retires the session; a newer Multidex root reaches
// it as a one-time update note instead (native_host_policy.go). A known interrupted
// session can resume with its saved host observations and the new user input;
// an uncertain delivery or tool effect requires a fresh bootstrap.

// NativeContext records how a call reached the CLI agent's own session.
type NativeContext struct {
	Kind       string `json:"kind"`
	BaseSHA256 string `json:"base_sha256,omitempty"`
	Action     string `json:"action"`
	NativeID   string `json:"native_id,omitempty"`
	Generation uint64 `json:"generation"`
	// Reason names why this call started a new session instead of continuing.
	Reason        string `json:"reason,omitempty"`
	DeltaMessages int    `json:"delta_messages,omitempty"`
	// Withheld counts earlier messages replaced by markers so that a bootstrap
	// fits the CLI's intake.
	WithheldMessages int `json:"withheld_messages,omitempty"`
	WithheldBytes    int `json:"withheld_bytes,omitempty"`
	// BootstrapProjection is a prepared create/reseed payload, never a claim
	// that a healthy resume omitted history. The terminal Native action records
	// whether inference actually needed that fallback.
	BootstrapProjection *CodexBootstrapProjection `json:"bootstrap_projection,omitempty"`
}

// nativeCursor is what the native session holds after this turn's last
// successful call: the messages Multidex sent, by length and digest, and the
// reply the CLI gave. The next call appends only what follows them.
type nativeCursor struct {
	kind      string
	sentLen   int
	prefixSHA string
	lastReply string
	factsSHA  string
	planSHA   string
	compacted bool
}

// nativeFactsPrefix opens the Smart Memory announcement when it travels as
// user-role host text rather than in the session's fixed system text.
const nativeFactsPrefix = "Multidex host policy for Smart Memory in this conversation:"

// agyIntakeBudget keeps an Antigravity bootstrap under the CLI's per-message
// intake with room for the transport preamble and the transcript's labels.
const agyIntakeBudget = inference.AntigravityIntakeBytes - 8192

const (
	defaultNativeWindow    = 200_000 // tokens, while no answer has named the model's window
	minNativeHistoryBudget = 64 << 10
)

// nativePromptTooLong recognizes how the CLIs say that an input does not fit.
func nativePromptTooLong(detail string) bool {
	detail = strings.ReplaceAll(strings.ToLower(detail), "_", " ")
	for _, words := range []string{"prompt is too long", "prompt too long", "input is too long", "input too long", "too many tokens",
		"context window", "context length", "maximum context"} {
		if strings.Contains(detail, words) {
			return true
		}
	}
	return false
}

func nativeFingerprintFor(tools bool, turn Turn, system string, target *EditTarget) nativeFingerprint {
	policy := "ordinary"
	if tools {
		policy = "managed"
	}
	return nativeFingerprint{Policy: policy, Model: turn.Model, SystemSHA256: sha256Hex([]byte(system)),
		EditTargetSHA256: editTargetSHA256(target), Basis: nativeContextBasis(turn.Context), Protocol: nativeProtocol}
}

// nativeContextBasis names the history projection the session was built on. A
// context checkpoint replaces the covered history, so a session bootstrapped
// from the full history cannot be appended to from the checkpoint view.
func nativeContextBasis(assembly *ContextAssembly) string {
	basis := "full"
	if assembly != nil && assembly.Checkpoint != nil && assembly.Checkpoint.ID != "" {
		basis = "checkpoint:" + assembly.Checkpoint.ID
	}
	// An edited working history rotates the CLI session: its transcript still
	// holds the original records.
	if assembly != nil && assembly.WorkingHistory > 0 {
		basis += fmt.Sprintf("@history-%d", assembly.WorkingHistory)
	}
	return basis
}

func nativeFingerprintDifference(have, want nativeFingerprint) string {
	switch {
	case have.Protocol != want.Protocol:
		return "protocol"
	case have.Policy != want.Policy:
		return "policy"
	case have.Model != want.Model:
		return "model"
	case have.SystemSHA256 != want.SystemSHA256:
		return "system"
	case have.EditTargetSHA256 != want.EditTargetSHA256:
		return "edit_target"
	case have.Basis != want.Basis:
		return "basis"
	}
	return "fingerprint"
}

// nativeResumeBlocker reports why the binding cannot continue this call, or ""
// when it can. cursor is this turn's cursor after an earlier call of the same
// turn; prev is the turn before this one, whose final answer a resumed session
// must hold as its last reply.
func nativeResumeBlocker(b *nativeBinding, cursor *nativeCursor, turn Turn, prev *Turn, fp nativeFingerprint, cwd string) string {
	switch {
	case b == nil:
		return "new"
	case b.NativeID == "":
		return "no_session"
	case b.State == nativeStateSuspect:
		return "suspect"
	case b.CWD != cwd:
		return "workspace"
	case b.Fingerprint != fp:
		return nativeFingerprintDifference(b.Fingerprint, fp)
	}
	if cursor != nil {
		if b.State == nativeStatePending && b.PendingTurnID == turn.ID && cursor.kind == b.Kind {
			return ""
		}
		return "cursor"
	}
	if b.State != nativeStateClean && b.State != nativeStateInterrupted && b.State != nativeStateUnsubmitted {
		return "pending"
	}
	if b.Delivered == nil || prev == nil || turn.Number != prev.Number+1 ||
		b.Delivered.TurnNumber != prev.Number || b.Delivered.TurnID != prev.ID {
		return "continuity"
	}
	if b.State == nativeStateClean && (!b.Delivered.Final || prev.State != "completed" && prev.State != "incomplete") ||
		b.State == nativeStateInterrupted && (b.Delivered.Final || !nativeInterruptedTurn(prev)) ||
		b.State == nativeStateUnsubmitted && (b.Delivered.Final || !nativeUnsubmittedTurn(prev)) ||
		b.Delivered.HostStateSHA256 != "" && b.Delivered.HostStateSHA256 != nativeTurnDigest(*prev) {
		return "history"
	}
	return ""
}

func messagesSHA256(messages []inference.Message) string {
	raw, _ := json.Marshal(messages)
	return sha256Hex(raw)
}

// delta returns the messages this call appends after the cursor. It fails when
// the messages no longer extend what the session holds: a rewritten prefix, a
// reply the host changed, or nothing new at all.
func (c *nativeCursor) delta(messages []inference.Message) ([]inference.Message, bool) {
	if c == nil || len(messages) <= c.sentLen || messagesSHA256(messages[:c.sentLen]) != c.prefixSHA {
		return nil, false
	}
	var delta []inference.Message
	next := messages[c.sentLen]
	switch {
	case next.Role == "assistant" && next.Content == c.lastReply:
		delta = messages[c.sentLen+1:]
	case next.Role == "user":
		// The host appended a note without echoing the reply, which the
		// session produced itself and already holds.
		delta = messages[c.sentLen:]
	}
	if len(delta) == 0 {
		return nil, false
	}
	return append([]inference.Message(nil), delta...), true
}

func nativeFactsMessage(facts string) inference.Message {
	return inference.Message{Role: "user", Content: nativeFactsPrefix + facts}
}

func nativeLivePolicyMessage(rules string) inference.Message {
	return inference.Message{Role: "user", Content: "[Multidex current host policy]\n" + strings.TrimSpace(rules)}
}

// An existing CLI session keeps its exact pre-policy system and fingerprint.
// Only these known host insertions may instead travel in its current delta;
// changes to the user's root, model, context basis or other identity still rotate.
func nativeLivePolicyLegacyRoot(current string, offset int, have, want nativeFingerprint) (string, string, bool) {
	if offset < 0 || offset > len(current) || !strings.HasPrefix(current[offset:], currentToolActionRules) {
		return "", "", false
	}
	withoutAction := current[:offset] + current[offset+len(currentToolActionRules):]
	candidates := []struct{ root, rules string }{{withoutAction, currentToolActionRules}}
	// The build verification policy was also introduced after 0.7.94. Remove
	// it only at its exact host-owned position, outside the user's pinned root.
	buildPrefix := currentBuildRuntimeRules + currentAppMenuRules
	if index := strings.Index(current[offset:], buildPrefix+currentBuildVerificationRules); index >= 0 {
		index += offset + len(buildPrefix)
		withoutBuild := current[:index] + current[index+len(currentBuildVerificationRules):]
		withoutBoth := withoutBuild[:offset] + withoutBuild[offset+len(currentToolActionRules):]
		candidates = append(candidates, struct{ root, rules string }{withoutBuild, currentBuildVerificationRules},
			struct{ root, rules string }{withoutBoth, currentToolActionRules + currentBuildVerificationRules})
	}
	for _, candidate := range candidates {
		expected := want
		expected.SystemSHA256 = sha256Hex([]byte(candidate.root))
		if have == expected {
			return candidate.root, candidate.rules, true
		}
		// Older memory roots already have an exact compatibility contract.
		if older, matched := nativeMemoryLegacyRoot(candidate.root, offset, have, expected); matched {
			return older, candidate.rules, true
		}
	}
	return "", "", false
}

// nativeRootMessage restates the root for Antigravity, which keeps the root
// only in its bootstrap and may have compacted it away.
func nativeRootMessage(system string) inference.Message {
	return inference.Message{Role: "user", Content: "Multidex instructions restated after your context compaction; they are unchanged since the start of this conversation and still apply:\n" + system}
}

func nativeSessionLabel(sessionID string) string {
	short := strings.TrimPrefix(sessionID, "chat-")
	if len(short) > 8 {
		short = short[:8]
	}
	return "Multidex " + short
}

// nativeTranscriptBytes estimates what a CLI receives for a bootstrap.
func nativeTranscriptBytes(system string, messages []inference.Message) int {
	total := len(system) + 64
	for _, message := range messages {
		total += len(message.Content) + 16
	}
	return total
}

// fitNativeBootstrap keeps a bootstrap under the CLI's intake. It replaces the
// largest earlier messages, largest first, by markers that name the withheld
// size and where the text can still be read, and then leaves out the oldest ones;
// the first message and the whole current turn (from index current) stay intact.
// It returns the fitted copy and what was withheld; a current turn that does not
// fit is left to the provider's own error.
func fitNativeBootstrap(system string, messages []inference.Message, current, budget int, protected ...int) ([]inference.Message, int, int) {
	total := nativeTranscriptBytes(system, messages)
	if total <= budget {
		return messages, 0, 0
	}
	fitted := append([]inference.Message(nil), messages...)
	var candidates []int
	for index := 1; index < current && index < len(fitted); index++ {
		if slices.Contains(protected, index) {
			continue
		}
		if len(nativeWithheldMarker(len(fitted[index].Content), fitted[index].Role)) < len(fitted[index].Content) {
			candidates = append(candidates, index)
		}
	}
	sort.SliceStable(candidates, func(a, b int) bool { return len(fitted[candidates[a]].Content) > len(fitted[candidates[b]].Content) })
	count, bytes := 0, 0
	for _, index := range candidates {
		if total <= budget {
			break
		}
		size := len(fitted[index].Content)
		marker := nativeWithheldMarker(size, fitted[index].Role)
		if len(marker) >= size {
			continue
		}
		fitted[index].Content = marker
		total -= size - len(marker)
		count++
		bytes += size
	}
	if total <= budget {
		return fitted, count, bytes
	}
	short, dropped := dropOldestMessages(fitted, current, total-budget, protected)
	for _, index := range dropped {
		if fitted[index].Content == messages[index].Content { // not counted above
			count++
			bytes += len(messages[index].Content)
		}
	}
	return short, count, bytes
}

// dropOldestMessages leaves out as many of the oldest earlier messages as free the
// excess, and none when even all of them would not.
func dropOldestMessages(messages []inference.Message, current, excess int, protected []int) ([]inference.Message, []int) {
	excess += len(nativeDroppedMarker(len(messages))) + 16
	var dropped []int
	for index := 1; index < min(current, len(messages)) && excess > 0; index++ {
		if !slices.Contains(protected, index) {
			dropped = append(dropped, index)
			excess -= len(messages[index].Content) + 16
		}
	}
	if excess > 0 {
		return messages, nil
	}
	short := make([]inference.Message, 0, len(messages)-len(dropped)+1)
	for index, message := range messages {
		if index == dropped[0] {
			short = append(short, inference.Message{Role: "user", Content: nativeDroppedMarker(len(dropped))})
		}
		if _, left := slices.BinarySearch(dropped, index); !left {
			short = append(short, message)
		}
	}
	return short, dropped
}

func nativeDroppedMarker(count int) string {
	return fmt.Sprintf("[withheld: the %d oldest messages of this conversation, which is longer than a new session takes. Do not guess what they contained: search the history of this conversation, or ask the user.]", count)
}

func nativeWithheldMarker(size int, role string) string {
	return fmt.Sprintf("[withheld: %d bytes of earlier %s content. This conversation exceeded the backend's intake limit, so the largest earlier messages were left out. Do not guess what they contained: re-read a tool result with results.read using its ref, read sources with sources.read, or ask the user.]", size, role)
}

func nativeSaveError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &Error{Code: "storage", Detail: "record native session: " + err.Error()}
}

// finalizeNativeBinding runs when a turn has its final state and before the
// conversation accepts another turn: a completed or incomplete answer from the
// session makes the binding clean; an eligible interruption retains the exact
// session for reconciliation, and other failures leave it suspect. The caller
// must save the final turn successfully before advancing the native binding,
// and hold the admissions lifetime gate throughout this finalization.
func (s *Service) finalizeNativeBinding(conv *conversation, run *activeTurn, final Turn) {
	kind := s.nativeConversationKind(conv, executionRoute(final).Provider)
	if kind == "" || !s.nativeEnabled() {
		return
	}
	conv.mu.Lock()
	sessionID, internal := conv.meta.ID, systemWorker(conv.meta)
	conv.mu.Unlock()
	if internal {
		return
	}
	slot := s.nativeSlot(conv, kind)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	binding := slot.latest()
	if binding == nil || binding.State != nativeStatePending && binding.State != nativeStateInterrupted && binding.State != nativeStateUnsubmitted || binding.PendingTurnID != final.ID {
		return
	}
	settled := cloneNativeBinding(*binding)
	binding = &settled
	binding.PendingTurnID, binding.Recovery = "", nil
	if binding.State == nativeStateUnsubmitted && nativeUnsubmittedTurn(&final) {
		binding.Delivered = &nativeDelivered{TurnNumber: final.Number, TurnID: final.ID, LastCallID: final.CompletionID, HostStateSHA256: nativeTurnDigest(final)}
	} else if run.native != nil && (final.State == "completed" || final.State == "incomplete") {
		binding.State, binding.Carried = nativeStateClean, nil
		binding.Delivered = &nativeDelivered{TurnNumber: final.Number, TurnID: final.ID, Final: true, LastCallID: final.CompletionID, HostStateSHA256: nativeTurnDigest(final)}
	} else if nativeInterruptedTurn(&final) && (run.native != nil || binding.State == nativeStateInterrupted) {
		binding.State = nativeStateInterrupted
		binding.Delivered = &nativeDelivered{TurnNumber: final.Number, TurnID: final.ID, LastCallID: final.CompletionID, HostStateSHA256: nativeTurnDigest(final)}
	} else {
		binding.State = nativeStateSuspect
	}
	run.native = nil
	if err := s.saveNativeSlotAdmitted(sessionID, slot, binding); err != nil {
		s.keepUnsavedNative(sessionID, slot, binding, err)
	}
}
