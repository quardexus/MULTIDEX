// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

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
// size and where the text can still be read; the first message and the whole
// current turn (from index current) stay intact. It returns the fitted copy
// and what was withheld; a context that still does not fit is left to the
// provider's own error.
func fitNativeBootstrap(system string, messages []inference.Message, current, budget int, protected ...int) ([]inference.Message, int, int) {
	total := nativeTranscriptBytes(system, messages)
	if total <= budget {
		return messages, 0, 0
	}
	fitted := append([]inference.Message(nil), messages...)
	var candidates []int
	for index := 1; index < current && index < len(fitted); index++ {
		keep := false
		for _, pinned := range protected {
			if index == pinned {
				keep = true
				break
			}
		}
		if keep {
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
	return fitted, count, bytes
}

func nativeWithheldMarker(size int, role string) string {
	return fmt.Sprintf("[withheld: %d bytes of earlier %s content. This conversation exceeded the backend's intake limit, so the largest earlier messages were left out. Do not guess what they contained: re-read a tool result with results.read using its ref, read sources with sources.read, or ask the user.]", size, role)
}

// completeNative runs one call of a public conversation in the CLI's own
// session. The slot serializes the conversation's calls of this kind and
// guards its binding; OnID and the commits below run on this goroutine while
// the slot is held.
func (s *Service) completeNative(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, kind string, tools bool, facts string, memorySystemOffset int, request inference.Request) (inference.Result, error) {
	slot := s.nativeSlot(conv, kind)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	conv.mu.Lock()
	sessionID, target := conv.meta.ID, cloneEditTarget(conv.meta.EditTarget)
	origin := conv.meta.Native
	var prev *Turn
	for index := range conv.turns {
		if conv.turns[index].Number+1 == turn.Number {
			previous := conv.turns[index]
			prev = &previous
			break
		}
	}
	queue := cloneMessageQueue(conv.queue)
	flow, history := cloneFlowPin(conv.meta.Flow), append([]Turn(nil), conv.turns...)
	conv.mu.Unlock()
	s.loadNativeSlot(sessionID, kind, slot)
	if slot.unsaved != nil {
		if err := s.saveNativeSlot(sessionID, slot, slot.unsaved); err != nil {
			return inference.Result{}, nativeSaveError(ctx, err)
		}
	}
	if run.native == nil && run.quotaNative == nil && slot.binding != nil {
		recovered := cloneNativeBinding(*slot.binding)
		s.recoverInterruptedNative(sessionID, &recovered, prev, queue)
		if !reflect.DeepEqual(recovered, *slot.binding) {
			if err := s.saveNativeSlot(sessionID, slot, &recovered); err != nil {
				return inference.Result{}, nativeSaveError(ctx, err)
			}
		}
	}
	cwd := filepath.Join(s.nativeRoot, kind)
	if origin != nil {
		cwd = origin.Descriptor.Cwd
	}
	fingerprint := nativeFingerprintFor(tools, turn, request.System, target)
	now := time.Now().UTC()
	original := request.Messages
	// Plan state is host context, not a new user input or a rewritten logical
	// history prefix. Track its delivery separately from the native cursor.
	plan := taskPlanForRun(conv, run, turn.Mode)
	planSHA := ""
	if plan != nil {
		planSHA = plan.SHA256
	}
	start := min(run.nativeStart, len(original))
	binding := slot.binding
	if binding != nil {
		copy := cloneNativeBinding(*binding)
		binding = &copy
	}
	memoryActive := facts != ""
	legacyHostRules := ""
	base, hostSuffix := request.System, ""
	if memorySystemOffset >= 0 && memorySystemOffset <= len(request.System) {
		base, hostSuffix = request.System[:memorySystemOffset], request.System[memorySystemOffset:]
	}
	currentSystem := request.System
	hostSuffixSHA := sha256Hex([]byte(hostSuffix))
	stableHostRoot := false
	if binding != nil && binding.CWD == cwd {
		expected := fingerprint
		expected.SystemSHA256 = binding.Fingerprint.SystemSHA256
		if expected == binding.Fingerprint {
			if !validNativeHostRoot(binding.HostRoot, base, binding.Fingerprint) && fingerprint == binding.Fingerprint {
				// No compatibility inference is needed when the entire root is
				// identical; establish (or re-prove a damaged cache's) host
				// assembly boundary from the exact full fingerprint.
				binding.HostRoot = newNativeHostRoot(request.System, base)
			} else if binding.HostRoot == nil {
				binding.HostRoot = s.recoverNativeHostRoot(sessionID, binding, base, flow, history)
				if binding.HostRoot != nil && nativeLegacyMemoryRoot(binding.HostRoot, base) {
					// Only infer this for the migrated legacy root. A later successful
					// disable note has its own durable delivery state.
					binding.MemoryActive = true
				}
			}
			if validNativeHostRoot(binding.HostRoot, base, binding.Fingerprint) {
				request.System, fingerprint = binding.HostRoot.System, binding.Fingerprint
				stableHostRoot = true
			}
		}
	}
	if binding != nil && !stableHostRoot && binding.HostRoot == nil {
		if previousRoot, rules, matched := nativeLivePolicyLegacyRoot(request.System, memorySystemOffset, binding.Fingerprint, fingerprint); matched {
			// Native providers keep their initial root. Reassert the host policy
			// in current input without forcing a new CLI session or history replay.
			request.System, fingerprint = previousRoot, binding.Fingerprint
			legacyHostRules = rules
			if strings.HasPrefix(previousRoot[memorySystemOffset:], nativeLegacyMemoryRules) {
				binding.MemoryActive = true
			}
		}
		if previousRoot, matched := nativeMemoryLegacyRoot(request.System, memorySystemOffset, binding.Fingerprint, fingerprint); matched {
			binding.MemoryActive = true
			if run.quotaNative != nil {
				// A pending quota request keeps its exact old root and fingerprint.
				// Its already-pinned delta below must not pick up changed settings.
				request.System, fingerprint = previousRoot, binding.Fingerprint
			} else {
				binding.Fingerprint = fingerprint
			}
		}
	}
	var undispatched []Turn
	if origin == nil && kind == "codex" && run.native == nil && run.quotaNative == nil && !run.fallbackBootstrap && binding != nil && binding.State == nativeStateSuspect {
		conv.mu.Lock()
		history, durable := append([]Turn(nil), conv.turns...), conv.durable
		conv.mu.Unlock()
		if restored, gap := s.recoverRejectedCodexBootstrap(sessionID, binding, turn, history, durable, queue, fingerprint, cwd); restored != nil {
			binding, undispatched = restored, gap
		}
	}
	blocker := nativeResumeBlocker(binding, run.native, turn, prev, fingerprint, cwd)
	integrationChanged := false
	if origin != nil {
		blocker = importedResumeBlocker(origin, binding, run.native, turn, prev, fingerprint)
		integrationChanged = binding != nil && binding.Fingerprint != fingerprint
	}
	if blocker == "continuity" && run.native == nil && run.quotaNative == nil {
		if len(undispatched) == 0 {
			conv.mu.Lock()
			turns, durable := append([]Turn(nil), conv.turns...), conv.durable
			conv.mu.Unlock()
			// The archive is read outside the conversation lock.
			undispatched = nativeUndispatchedGap(binding, turn, turns, durable, queue, func(stopped Turn) bool {
				return s.nativeCallNeverDispatched(sessionID, binding.NativeID, stopped)
			})
		}
		if len(undispatched) != 0 {
			blocker = ""
		}
	}
	// A stopped recovery call that may have reached the CLI carried these
	// earlier turns too, and nothing proves that they arrived.
	var carried []Turn
	if blocker == "" && run.native == nil && run.quotaNative == nil && len(binding.Carried) != 0 {
		if carried = nativeCarriedTurns(binding, history, queue); carried == nil {
			blocker = "history"
		}
	}
	if run.fallbackBootstrap {
		blocker = "fallback"
		run.fallbackBootstrap = false
	}
	if blocker == "" && run.native == nil && run.quotaNative == nil && binding.ReconcileAfter != 0 {
		conv.mu.Lock()
		if binding.ReconcileAfter < turn.Number-1 && turn.Number-1 <= uint64(len(conv.turns)) {
			start := binding.ReconcileAfter
			// A recovered question boundary has a host question/answer that
			// the native session has not seen, unlike a completed boundary.
			if nativeInterruptedTurn(&conv.turns[start-1]) {
				start--
			}
			undispatched = append([]Turn(nil), conv.turns[start:turn.Number-1]...)
		}
		conv.mu.Unlock()
	}
	if !memoryActive && binding != nil && binding.MemoryActive && blocker == "" && run.quotaNative == nil {
		facts = nativeMemoryDisabledFacts
	}
	var delta []inference.Message
	quotaPlan := run.quotaNative
	if quotaPlan != nil {
		if !quotaPlan.valid(binding, turn, fingerprint, cwd, original) || nativeInputUncertain(queue, turn.ID) {
			return inference.Result{}, quotaResumeError("native identity, context or delivery changed")
		}
		var err error
		delta, err = quotaRetryDelta(quotaPlan, original)
		if err != nil {
			return inference.Result{}, err
		}
		blocker = ""
	} else if blocker == "" {
		if run.native != nil {
			var ok bool
			if delta, ok = run.native.delta(original); !ok {
				blocker = "cursor"
			} else if facts != "" {
				// A native compaction may summarize away the exact evidence that
				// this turn already recalled. Restore only its validated memory,
				// without running another lookup or replaying user/tool input.
				if run.native.compacted && turn.Context != nil {
					recalled := make([]inference.Message, 0, len(turn.Context.Memory)+len(delta))
					for _, evidence := range turn.Context.Memory {
						recalled = append(recalled, memoryEvidenceMessage(evidence))
					}
					delta = append(recalled, delta...)
				}
				if run.native.compacted || sha256Hex([]byte(facts)) != run.native.factsSHA {
					delta = append([]inference.Message{nativeFactsMessage(facts)}, delta...)
				}
			}
		} else {
			// The turn's opening: its text and evidence, never the history the
			// session already holds.
			delta = append([]inference.Message(nil), original[start:]...)
			if facts != "" && (binding == nil || binding.MemoryFactsSHA256 != sha256Hex([]byte(facts))) {
				delta = append([]inference.Message{nativeFactsMessage(facts)}, delta...)
			}
			if len(delta) == 0 {
				blocker = "cursor"
			}
		}
	}
	if quotaPlan == nil && blocker == "" && plan != nil {
		if run.native == nil || run.native.planSHA != plan.SHA256 || run.native.compacted {
			// A native session retains the checklist between tool calls. Refresh
			// only at a new turn, a durable change or a compaction boundary;
			// runTools separately reconciles unfinished work before accepting a
			// final answer. Repeated reminders would become permanent history.
			delta = append([]inference.Message{plan.Full}, delta...)
		}
	}
	recoveredDelta := false
	var recoveryTurns []Turn
	recoveryStart := 0
	if quotaPlan == nil && blocker == "" {
		if len(undispatched) != 0 {
			recoveryTurns = append([]Turn(nil), undispatched...)
		} else if run.native == nil && (binding.State == nativeStateInterrupted || binding.State == nativeStateUnsubmitted) {
			recoveryTurns = []Turn{*prev}
		}
		if len(recoveryTurns) != 0 {
			// The turns a stopped call carried precede its boundary.
			recoveryTurns = append(append([]Turn(nil), carried...), recoveryTurns...)
		}
	}
	if len(recoveryTurns) != 0 {
		notes := make([]inference.Message, 0, len(recoveryTurns))
		for _, stopped := range recoveryTurns {
			note, cleanup, err := s.nativeInterruptionMessage(ctx, sessionID, turn.Provider, turn.Mode, stopped)
			defer cleanup()
			if err != nil {
				return inference.Result{}, err
			}
			notes = append(notes, note)
		}
		delta = append(notes, delta...)
		recoveredDelta = true
	}
	reanchor := quotaPlan == nil && blocker == "" && (kind == "agy" || origin != nil) && binding.ReanchorRoot
	compacted := run.native != nil && run.native.compacted
	// A session that started under an earlier Multidex root keeps its own
	// system text and continues. The complete current system reaches it once
	// as an update, and again whenever a compaction may have dropped that
	// update; a quota retry stays an immutable packet (FLW-05).
	rootUpdate := stableHostRoot && quotaPlan == nil && blocker == "" && staleNativeRoot(binding.HostRoot) &&
		(binding.HostRoot.DeliveredRootVersion != rootVersion || binding.HostRoot.Refresh || reanchor || compacted)
	if reanchor && origin == nil && !rootUpdate {
		delta = append([]inference.Message{nativeRootMessage(request.System)}, delta...)
		recoveryStart++
	}
	if origin != nil {
		if blocker != "" {
			return inference.Result{}, &Error{Code: "native_resume", Detail: "cannot safely resume imported native session: " + blocker + "; the external session has not been replaced"}
		}
		if integrationChanged || reanchor || rootUpdate {
			integration := request.System
			if rootUpdate {
				integration = currentSystem
			}
			delta = append([]inference.Message{importedNativeIntegration(integration)}, delta...)
			recoveryStart++
		}
		binding.Fingerprint = fingerprint
	} else if rootUpdate {
		delta = append([]inference.Message{nativeRootUpdateMessage(currentSystem)}, delta...)
		recoveryStart++
	}
	if legacyHostRules != "" && quotaPlan == nil && blocker == "" {
		delta = append(delta, nativeLivePolicyMessage(legacyHostRules))
	}
	if blocker != "" {
		run.native = nil
		delta = nil
		if binding == nil {
			binding = newNativeBinding(kind)
		}
		// A genuine identity/history change uses the current root for its new
		// session, not the older root retained only for safe continuation.
		request.System = currentSystem
		fingerprint = nativeFingerprintFor(tools, turn, request.System, target)
		binding.rotate(blocker, fingerprint, cwd, now)
		binding.HostRoot = newNativeHostRoot(request.System, base)
		stableHostRoot = true
	}
	// A resumed CLI keeps its original system. Current host instructions are
	// delivered once per revision, and again after native compaction. A quota
	// retry is an immutable packet and must not pick up any mutable policy.
	hostPolicyDelivered := false
	profile := taskInstructionsFor(nil, turn)
	profileDelivered := false
	if quotaPlan == nil && blocker == "" && profile != nil && (binding.TaskInstructionsSHA256 != profile.SHA256 || binding.TaskInstructionsRefresh || compacted || reanchor) {
		delta = append(delta, taskInstructionsMessage(profile))
		profileDelivered = true
	}
	// Compare against the last delivered policy, not merely the immutable root:
	// a setting may return to its bootstrap value after an intervening override.
	// Reanchoring an identical root already delivers that current value.
	hostPolicyNeeded := request.System != currentSystem && (binding.HostRoot == nil || binding.HostRoot.HostSuffixSHA256 != hostSuffixSHA || binding.HostRoot.Refresh || reanchor || compacted) ||
		request.System == currentSystem && (compacted || binding.HostRoot != nil && (binding.HostRoot.Refresh || binding.HostRoot.HostSuffixSHA256 != "" && binding.HostRoot.HostSuffixSHA256 != hostSuffixSHA)) && !reanchor
	if rootUpdate {
		// The root update carries the complete current system, suffix included.
		hostPolicyDelivered = true
	} else if stableHostRoot && quotaPlan == nil && blocker == "" && (hostSuffix != "" || request.System != currentSystem) && hostPolicyNeeded {
		delta = append(delta, nativeHostPolicyMessage(hostSuffix))
		hostPolicyDelivered = true
	}
	if recoveredDelta && blocker == "" {
		// Recovery includes its current request, memory, plan and host policy.
		// Check the actual combined payload; never discard a proven native
		// session just because protected reconciliation input is too large.
		oversized := kind == "codex" && inference.CodexDeltaCharacters(delta) > inference.CodexIntakeCharacters ||
			kind == "agy" && nativeTranscriptBytes("", delta) > agyIntakeBudget
		if oversized {
			// Ordinary recovery stays byte-for-byte exact. Only after the whole
			// delta fails intake may proven settled receipts use durable refs.
			// Positions identify host notes; user-authored lookalikes are untouched.
			for index, stopped := range recoveryTurns {
				note, cleanup, err := s.nativeInterruptionMessageProjected(ctx, sessionID, turn.Provider, turn.Mode, stopped)
				defer cleanup()
				if err != nil {
					return inference.Result{}, err
				}
				position := recoveryStart + index
				if len(note.Content) < len(delta[position].Content) {
					delta[position] = note
				}
			}
		}
		if kind == "codex" {
			characters := inference.CodexDeltaCharacters(delta)
			if characters > inference.CodexIntakeCharacters {
				return inference.Result{}, &inference.CodexIntakeError{Characters: characters, Limit: inference.CodexIntakeCharacters}
			}
		} else if kind == "agy" && nativeTranscriptBytes("", delta) > agyIntakeBudget {
			return inference.Result{}, nativeAntigravityReconciliationError(nativeTranscriptBytes("", delta))
		}
	}
	native := &inference.NativeSessionRequest{WorkDir: cwd, Label: nativeSessionLabel(sessionID)}
	if origin != nil {
		native.Imported, native.RequireResume, native.ImportID, native.ProfileID = true, true, origin.ID, origin.Descriptor.Ref.ProfileID
		native.ArtifactDir = filepath.Join(s.nativeRoot, "imports", sessionID)
	}
	steering := &nativeSteeringCall{ctx: ctx, route: FallbackRoute{Provider: request.Provider, Model: request.Model, Effort: request.Effort}}
	native.OnSteer = func(handle inference.NativeSteerer) { s.setNativeSteerer(conv, run, steering, handle) }
	native.OnQuestion = func(questionContext context.Context, question inference.NativeQuestionRequest) (inference.NativeQuestionResponse, error) {
		return s.askNativeQuestion(questionContext, conv, run, question)
	}
	if blocker == "" {
		native.Action, native.ID, native.Delta = inference.NativeActionResume, binding.NativeID, delta
		native.RequireResume = native.RequireResume || binding.ReconcileAfter != 0
	} else {
		native.Action = inference.NativeActionCreate
	}
	if quotaPlan != nil {
		if quotaPlan.ID == "" {
			native.Action = inference.NativeActionCreate
		} else {
			native.RetryBootstrap = quotaPlan.Bootstrap
			native.RequireResume = true
		}
	}
	// The whole context travels on a bootstrap and on a reseed inside a resume.
	// A public Antigravity conversation may have outgrown its intake by then.
	messages := original
	if facts != "" && quotaPlan == nil {
		messages = append(append([]inference.Message(nil), original...), nativeFactsMessage(facts))
	}
	retryBootstrap := quotaPlan != nil && quotaPlan.Bootstrap && quotaPlan.BootstrapPacket
	if retryBootstrap {
		messages = delta
	}
	fitStart := start
	if plan != nil && !retryBootstrap {
		// This exact snapshot is also available to a bootstrap/reseed. It is
		// current host data, so AGY intake fitting cannot replace it with a
		// historical-content marker. Quota deltas above stay byte-identical to
		// their saved accepted/rejected input contract.
		fitStart = min(start, max(0, len(messages)-1))
		messages = withTaskPlanMessage(messages, plan.Full)
	}
	if legacyHostRules != "" && quotaPlan == nil {
		messages = append(append([]inference.Message(nil), messages...), nativeLivePolicyMessage(legacyHostRules))
	}
	if stableHostRoot && quotaPlan == nil {
		// Keep reseed/bootstrap ready with current host policy even when the
		// normal resume has already seen it. Never replay this full history on
		// a healthy resume. A reseed starts from the session's own system, so
		// it needs the current root as an update when that system predates it.
		if staleNativeRoot(binding.HostRoot) {
			messages = append(append([]inference.Message(nil), messages...), nativeRootUpdateMessage(currentSystem))
		} else if request.System != currentSystem {
			messages = append(append([]inference.Message(nil), messages...), nativeHostPolicyMessage(hostSuffix))
		}
		if request.System == currentSystem && (native.Action == inference.NativeActionCreate || reanchor) {
			hostPolicyDelivered = true // a bootstrap/reanchor actually delivers this root
		}
	}
	withheldMessages, withheldBytes := 0, 0
	if kind == "agy" && !retryBootstrap {
		profileIndex := 0
		if target != nil {
			profileIndex++
		}
		if profile == nil {
			profileIndex = -1
		}
		messages, withheldMessages, withheldBytes = fitNativeBootstrap(request.System, messages, fitStart, agyIntakeBudget, profileIndex)
	}
	request.Messages = messages
	var bootstrapProjection *CodexBootstrapProjection
	if kind == "codex" {
		if quotaPlan == nil && origin == nil {
			conv.mu.Lock()
			history, durable := append([]Turn(nil), conv.turns...), conv.durable
			if last := len(history) - 1; last > 0 && history[last].ID == turn.ID {
				// Candidates mirror the assembler, which replays the working history.
				if prior, _, err := s.workingTurnsLocked(conv, history[:last]); err == nil {
					history = append(prior, history[last])
				}
			}
			checkpoint := cloneContextCheckpoint(conv.checkpoint)
			conv.mu.Unlock()
			if turn.Context == nil || turn.Context.Checkpoint == nil {
				checkpoint = nil
			} else if checkpoint == nil || checkpoint.View.ID != turn.Context.Checkpoint.ID {
				return inference.Result{}, &Error{Code: "context", Detail: "The pinned context checkpoint is unavailable; native input was not sent"}
			}
			projected, projection, projectionErr := projectCodexBootstrap(sessionID, history, durable, checkpoint, target, turn, request.System, messages, fitStart, tools)
			bootstrapProjection = projection
			if projection != nil {
				native.BootstrapMessages = projected
			}
			if projectionErr != nil && native.Action == inference.NativeActionCreate {
				return inference.Result{}, projectionErr
			}
		}
		characters := inference.CodexDeltaCharacters(native.Delta)
		if native.RetryBootstrap {
			characters = inference.CodexBootstrapCharacters(request.System, messages, tools)
		}
		if native.Action == inference.NativeActionResume && characters > inference.CodexIntakeCharacters {
			err := &inference.CodexIntakeError{Characters: characters, Limit: inference.CodexIntakeCharacters}
			if nativeUndeliveredTurnSafe(conv, run, turn.ID) {
				binding.State, binding.PendingTurnID = nativeStateUnsubmitted, turn.ID
				binding.ReanchorRoot = binding.ReanchorRoot || origin != nil
				if saveErr := s.saveNativeSlot(sessionID, slot, binding); saveErr != nil {
					return inference.Result{}, saveErr
				}
				return inference.Result{}, &Error{Code: "native_unsubmitted", Detail: "native input was not sent: " + err.Error()}
			}
			return inference.Result{}, err
		}
	}
	if quotaPlan == nil && memoryActive {
		binding.MemoryActive = true
	}
	// A recovery delta carries input the session has not received yet; a call
	// refused before dispatch must leave the boundary it recovers from intact.
	undeliveredState := binding.State
	if quotaPlan == nil {
		// A quota retry keeps what its first attempt recorded.
		binding.Recovery = nil
		if recoveredDelta && binding.ReconcileAfter == 0 {
			// Saved with pending: after a crash or shutdown before dispatch,
			// restart recovery can still keep this boundary, and otherwise
			// knows which turns to send again.
			binding.Recovery = &nativeRecovery{From: undeliveredState, Turns: nativeTurnRefs(recoveryTurns)}
		}
	}
	binding.State, binding.PendingTurnID = nativeStatePending, turn.ID
	native.OnID = func(id string) error {
		if origin != nil && id != origin.Descriptor.Ref.ID {
			return &Error{Code: "native_resume", Detail: "provider returned a different session identity"}
		}
		if binding.NativeID != "" && binding.NativeID != id {
			// The provider reseeded: the recorded session could not continue.
			// The new one starts from the whole visible history instead.
			binding.retire("reseed", time.Now().UTC())
			binding.Generation++
			binding.Delivered = nil
			binding.Recovery, binding.Carried = nil, nil
		}
		binding.NativeID = id
		binding.State, binding.PendingTurnID = nativeStatePending, turn.ID
		return s.saveNativeSlot(sessionID, slot, binding)
	}
	if err := s.saveNativeSlot(sessionID, slot, binding); err != nil {
		return inference.Result{}, nativeSaveError(ctx, err)
	}
	request.Native = native
	assembly := ContextAssembly{Strategy: "full/1"}
	if turn.Context != nil {
		assembly = *turn.Context
	}
	assembly.Native = &NativeContext{Kind: kind, BaseSHA256: sha256Hex([]byte(base)), Action: native.Action, NativeID: binding.NativeID, Generation: binding.Generation,
		Reason: blocker, DeltaMessages: len(delta), WithheldMessages: withheldMessages, WithheldBytes: withheldBytes, BootstrapProjection: bootstrapProjection}
	turn.Context = &assembly
	inputMark := currentRunInputMark(conv, run)
	result, err := s.completeArchived(ctx, conv, run, turn, request)
	// This also closes a handle from an adapter that failed before its normal
	// cleanup. It waits for the exact native delivery's local durable receipt.
	native.OnSteer(nil)
	if steering.failure != nil {
		err = steering.failure
	}
	additional := newRunInputs(conv, run, inputMark)
	if err == nil && len(additional) > 0 {
		materialized, cleanup, materializeErr := s.materializeAttachmentContext(ctx, sessionID, turn.Provider, turn.Mode, additional)
		cleanup()
		if materializeErr != nil {
			err = materializeErr
		} else {
			original = append(append([]inference.Message(nil), original...), materialized...)
		}
	}
	outcome := result.Native
	if origin != nil && outcome != nil && outcome.ID != origin.Descriptor.Ref.ID {
		err = &Error{Code: "native_resume", Detail: "native result belongs to a different external session"}
	}
	if outcome != nil {
		if outcome.Reseeded && outcome.ReseedReason != "" && len(binding.Retired) > 0 && binding.Retired[len(binding.Retired)-1].Reason == "reseed" {
			binding.Retired[len(binding.Retired)-1].Reason = outcome.ReseedReason
		}
		if outcome.Compacted && kind == "agy" {
			binding.ReanchorRoot = true
		}
		if outcome.Compacted && binding.HostRoot != nil {
			binding.HostRoot.Refresh = true
		}
	}
	quotaBootstrap := request.Messages
	if kind == "codex" && !native.RetryBootstrap && len(native.BootstrapMessages) != 0 && (native.Action == inference.NativeActionCreate || outcome != nil && outcome.Reseeded) {
		quotaBootstrap = native.BootstrapMessages
	}
	if retained, quotaErr := s.retainQuotaNative(ctx, sessionID, run, turn, slot, binding, native, original, quotaBootstrap, result, err, steering.uncertain || steering.failure != nil || len(additional) > 0); retained {
		return result, quotaErr
	} else {
		err = quotaErr
	}
	if err != nil || outcome == nil || (!outcome.ExitedCleanly && !outcome.RuntimeReusable) || steering.uncertain {
		// Stop a resident process before clearing the ownership marker used by
		// outer finalization. No conversation mutex is held across process I/O.
		if closer, ok := s.deps.Completer.(nativeRuntimeCloser); ok && binding.NativeID != "" {
			_ = closer.CloseNativeRuntime(binding.NativeID)
		}
		// The session may hold input the host dropped, or nothing of this call.
		run.native = nil
		binding.State, binding.PendingTurnID = nativeStateSuspect, ""
		recovery := binding.Recovery
		binding.Recovery = nil
		var intakeError *inference.CodexIntakeError
		var agyIntakeError *inference.AntigravityIntakeError
		var agyVersionError *inference.AntigravityVersionError
		// The adapter refused the input before launch: too large for the CLI's
		// intake, or an AGY too old to pin a managed turn's review boundary.
		ownedIntakeRejected := origin == nil && (kind == "codex" && errors.As(err, &intakeError) ||
			kind == "agy" && (errors.As(err, &agyIntakeError) || errors.As(err, &agyVersionError))) && native.Action == inference.NativeActionResume &&
			outcome != nil && outcome.Action == inference.NativeActionResume && !outcome.Reseeded && outcome.ID == native.ID && nativeUndeliveredTurnSafe(conv, run, turn.ID)
		if err != nil && outcome != nil && outcome.InputNotSent && (origin != nil && outcome.ID == origin.Descriptor.Ref.ID || ownedIntakeRejected) && !steering.uncertain && steering.failure == nil && ctx.Err() == nil {
			binding.State, binding.PendingTurnID = nativeStateUnsubmitted, turn.ID
			if recoveredDelta {
				// The refused call carried earlier undelivered turns as recovery
				// notes, so none of them arrived either. Keep their boundary:
				// the next resume recovers every turn since it, this one included
				// (nativeUndispatchedGap), instead of only this turn.
				binding.State, binding.PendingTurnID = undeliveredState, ""
			} else if recovery != nil {
				// A refused quota retry repeats notes its first attempt may have
				// delivered; nothing proves that either attempt did.
				binding.Carried = recovery.Turns
			}
			// A host-owned session already holds its root. Intake rejection did
			// not compact it; preserve an existing reanchor without adding one.
			binding.ReanchorRoot = binding.ReanchorRoot || origin != nil
			err = &Error{Code: "native_unsubmitted", Detail: "native input was not sent: " + err.Error()}
		}
		if ctx.Err() != nil && nativeCancellationOnly(err) && binding.NativeID != "" && !steering.uncertain {
			binding.State, binding.PendingTurnID = nativeStateInterrupted, turn.ID
			conv.mu.Lock()
			dispatched := run.fallbackDispatched
			conv.mu.Unlock()
			// Codex app-server records its launch and thread/resume as dispatches
			// before turn/start sends the input. Its positive receipt for this
			// resume of the same session still proves that nothing arrived.
			unsent := !dispatched || outcome != nil && outcome.InputNotSent && !outcome.Reseeded &&
				outcome.Action == native.Action && outcome.ID == native.ID
			if recoveredDelta && unsent && binding.ReconcileAfter == 0 && steering.failure == nil && nativeUndeliveredTurnSafe(conv, run, turn.ID) {
				// Stopped before the call reached the CLI, which carried earlier
				// undelivered turns as recovery notes: none of them arrived. Keep
				// their boundary, as for a refusal. The next resume recovers every
				// turn since it, this one included, since its sealed call archive
				// records no dispatch or that receipt (nativeUndispatchedGap). A
				// legacy Codex recovery keeps its boundary through ReconcileAfter.
				binding.State, binding.PendingTurnID = undeliveredState, ""
			} else if recovery != nil {
				// The call may have reached the CLI, which can still have been
				// stopped before it read its input: nothing proves that the turns
				// it carried arrived. The next resume sends their notes again
				// before this turn's own; a duplicate is marked as possibly unseen.
				binding.Carried = recovery.Turns
			}
		}
		if saveErr := s.saveNativeSlot(sessionID, slot, binding); saveErr != nil {
			s.keepUnsavedNative(sessionID, slot, binding, saveErr)
		}
		return result, err
	}
	if reanchor {
		binding.ReanchorRoot = false
	}
	binding.ReconcileAfter = 0
	// The session answered: everything this call carried reached it.
	binding.Recovery, binding.Carried = nil, nil
	if quotaPlan == nil && profile != nil && (profileDelivered || native.Action == inference.NativeActionCreate || outcome.Reseeded) {
		binding.TaskInstructionsSHA256 = profile.SHA256
		binding.TaskInstructionsRefresh = false
	}
	if outcome.Compacted && profile != nil {
		binding.TaskInstructionsRefresh = true
	}
	if quotaPlan == nil {
		binding.MemoryActive = memoryActive
		// A compaction or reseed may drop the facts: the next turn sends them again.
		binding.MemoryFactsSHA256 = ""
		if facts != "" && !outcome.Compacted && !outcome.Reseeded {
			binding.MemoryFactsSHA256 = sha256Hex([]byte(facts))
		}
	}
	if stableHostRoot && quotaPlan == nil && staleNativeRoot(binding.HostRoot) && (rootUpdate || outcome.Reseeded) {
		// The update, or a reseed's bootstrap that carries it, reached the
		// session: later inputs need no other copy until a compaction.
		binding.HostRoot.DeliveredRootVersion = rootVersion
		hostPolicyDelivered = true
	}
	if stableHostRoot && quotaPlan == nil && hostPolicyDelivered {
		binding.HostRoot.HostSuffixSHA256 = hostSuffixSHA
		binding.HostRoot.Refresh = false
	}
	if binding.HostRoot != nil && outcome.Compacted {
		binding.HostRoot.Refresh = true
	}
	factsSHA := sha256Hex([]byte(facts))
	if quotaPlan != nil {
		// The retry deliberately used pinned context. Refresh mutable memory
		// preferences on the next ordinary continuation if one is needed.
		factsSHA = ""
	}
	run.native = &nativeCursor{kind: kind, sentLen: len(original), prefixSHA: messagesSHA256(original), lastReply: result.Text, factsSHA: factsSHA, planSHA: planSHA, compacted: outcome.Compacted}
	run.quotaNative = nil
	if saveErr := s.saveNativeSlot(sessionID, slot, binding); saveErr != nil {
		s.keepUnsavedNative(sessionID, slot, binding, saveErr)
	}
	return result, nil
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
