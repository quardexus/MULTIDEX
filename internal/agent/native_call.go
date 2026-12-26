// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

// nativeCall is one call of a public conversation in the CLI's own session. Its
// steps run in the order in which they stand here.
type nativeCall struct {
	s        *Service
	ctx      context.Context
	conv     *conversation
	run      *activeTurn
	turn     Turn
	kind     string
	tools    bool
	facts    string
	request  inference.Request
	slot     *nativeSlot
	cleanups []func() // run when the call ends

	// The conversation as the call found it.
	sessionID string
	target    *EditTarget
	origin    *nativeImportOrigin
	prev      *Turn
	queue     messageQueue
	flow      *FlowPin
	history   []Turn

	// The session. binding is a copy: it counts once it is saved to the slot.
	binding     *nativeBinding
	cwd         string
	fingerprint nativeFingerprint

	// The system text. A session keeps the one it started with, so later rules
	// reach it as input.
	base            string
	hostSuffix      string
	hostSuffixSHA   string
	currentSystem   string
	stableHostRoot  bool
	legacyHostRules string
	memoryActive    bool

	// What the session has not seen yet. A blocker names why it cannot continue.
	original           []inference.Message
	start              int
	plan               *taskPlanContext
	planSHA            string
	blocker            string
	integrationChanged bool
	undispatched       []Turn
	carried            []Turn
	quotaPlan          *quotaNativeRetry
	delta              []inference.Message
	recoveredDelta     bool
	recoveryTurns      []Turn
	recoveryStart      int

	// What the host adds to it.
	reanchor            bool
	rootUpdate          bool
	profile             *TaskInstructions
	profileDelivered    bool
	hostPolicyDelivered bool

	// The request.
	native              *inference.NativeSessionRequest
	steering            *nativeSteeringCall
	withheldMessages    int
	withheldBytes       int
	bootstrapProjection *CodexBootstrapProjection
	undeliveredState    string
}

// completeNative runs one call of a public conversation in the CLI's own
// session. The slot serializes the conversation's calls of this kind and
// guards its binding; OnID and every save run on this goroutine while the slot
// is held.
func (s *Service) completeNative(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, kind string, tools bool, facts string, memorySystemOffset int, request inference.Request) (inference.Result, error) {
	slot := s.nativeSlot(conv, kind)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	c := &nativeCall{s: s, ctx: ctx, conv: conv, run: run, turn: turn, kind: kind, tools: tools, facts: facts, request: request, slot: slot}
	defer c.cleanup()
	if err := c.load(); err != nil {
		return inference.Result{}, err
	}
	c.chooseRoot(memorySystemOffset)
	c.checkContinuity()
	if err := c.buildDelta(); err != nil {
		return inference.Result{}, err
	}
	if err := c.addRecovery(); err != nil {
		return inference.Result{}, err
	}
	if err := c.addHostUpdates(); err != nil {
		return inference.Result{}, err
	}
	if err := c.fitRecovery(); err != nil {
		return inference.Result{}, err
	}
	c.buildRequest()
	if err := c.buildContext(); err != nil {
		return inference.Result{}, err
	}
	if err := c.markPending(); err != nil {
		return inference.Result{}, err
	}
	return c.send()
}

func (c *nativeCall) cleanup() {
	for _, cleanup := range slices.Backward(c.cleanups) {
		cleanup()
	}
}

// load reads the conversation and its session record, and settles what an earlier
// call left unfinished.
func (c *nativeCall) load() error {
	c.conv.mu.Lock()
	c.sessionID, c.target = c.conv.meta.ID, cloneEditTarget(c.conv.meta.EditTarget)
	c.origin = c.conv.meta.Native
	for index := range c.conv.turns {
		if c.conv.turns[index].Number+1 == c.turn.Number {
			previous := c.conv.turns[index]
			c.prev = &previous
			break
		}
	}
	c.queue = cloneMessageQueue(c.conv.queue)
	c.flow, c.history = cloneFlowPin(c.conv.meta.Flow), append([]Turn(nil), c.conv.turns...)
	c.conv.mu.Unlock()
	c.s.loadNativeSlot(c.sessionID, c.kind, c.slot)
	if c.slot.unsaved != nil {
		if err := c.s.saveNativeSlot(c.sessionID, c.slot, c.slot.unsaved); err != nil {
			return nativeSaveError(c.ctx, err)
		}
	}
	if c.run.native == nil && c.run.quotaNative == nil && c.slot.binding != nil {
		recovered := cloneNativeBinding(*c.slot.binding)
		c.s.recoverInterruptedNative(c.sessionID, &recovered, c.prev, c.queue)
		if !reflect.DeepEqual(recovered, *c.slot.binding) {
			if err := c.s.saveNativeSlot(c.sessionID, c.slot, &recovered); err != nil {
				return nativeSaveError(c.ctx, err)
			}
		}
	}
	return nil
}

// chooseRoot finds the system text to continue with: the one the session already
// holds when the current one differs only in what the host may send as input.
func (c *nativeCall) chooseRoot(memorySystemOffset int) {
	c.cwd = filepath.Join(c.s.nativeRoot, c.kind)
	if c.origin != nil {
		c.cwd = c.origin.Descriptor.Cwd
	}
	c.fingerprint = nativeFingerprintFor(c.tools, c.turn, c.request.System, c.target)
	c.original = c.request.Messages
	// Plan state is host context, not a new user input or a rewritten logical
	// history prefix. Track its delivery separately from the native cursor.
	c.plan = taskPlanForRun(c.conv, c.run, c.turn.Mode)
	if c.plan != nil {
		c.planSHA = c.plan.SHA256
	}
	c.start = min(c.run.nativeStart, len(c.original))
	c.binding = c.slot.binding
	if c.binding != nil {
		copy := cloneNativeBinding(*c.binding)
		c.binding = &copy
	}
	c.memoryActive = c.facts != ""
	c.base, c.hostSuffix = c.request.System, ""
	if memorySystemOffset >= 0 && memorySystemOffset <= len(c.request.System) {
		c.base, c.hostSuffix = c.request.System[:memorySystemOffset], c.request.System[memorySystemOffset:]
	}
	c.currentSystem = c.request.System
	c.hostSuffixSHA = sha256Hex([]byte(c.hostSuffix))
	if c.binding != nil && c.binding.CWD == c.cwd {
		expected := c.fingerprint
		expected.SystemSHA256 = c.binding.Fingerprint.SystemSHA256
		if expected == c.binding.Fingerprint {
			if !validNativeHostRoot(c.binding.HostRoot, c.base, c.binding.Fingerprint) && c.fingerprint == c.binding.Fingerprint {
				// No compatibility inference is needed when the entire root is
				// identical; establish (or re-prove a damaged cache's) host
				// assembly boundary from the exact full fingerprint.
				c.binding.HostRoot = newNativeHostRoot(c.request.System, c.base)
			} else if c.binding.HostRoot == nil {
				c.binding.HostRoot = c.s.recoverNativeHostRoot(c.sessionID, c.binding, c.base, c.flow, c.history)
				if c.binding.HostRoot != nil && nativeLegacyMemoryRoot(c.binding.HostRoot, c.base) {
					// Only infer this for the migrated legacy root. A later successful
					// disable note has its own durable delivery state.
					c.binding.MemoryActive = true
				}
			}
			if validNativeHostRoot(c.binding.HostRoot, c.base, c.binding.Fingerprint) {
				c.request.System, c.fingerprint = c.binding.HostRoot.System, c.binding.Fingerprint
				c.stableHostRoot = true
			}
		}
	}
	if c.binding != nil && !c.stableHostRoot && c.binding.HostRoot == nil {
		if previousRoot, rules, matched := nativeLivePolicyLegacyRoot(c.request.System, memorySystemOffset, c.binding.Fingerprint, c.fingerprint); matched {
			// Native providers keep their initial root. Reassert the host policy
			// in current input without forcing a new CLI session or history replay.
			c.request.System, c.fingerprint = previousRoot, c.binding.Fingerprint
			c.legacyHostRules = rules
			if strings.HasPrefix(previousRoot[memorySystemOffset:], nativeLegacyMemoryRules) {
				c.binding.MemoryActive = true
			}
		}
		if previousRoot, matched := nativeMemoryLegacyRoot(c.request.System, memorySystemOffset, c.binding.Fingerprint, c.fingerprint); matched {
			c.binding.MemoryActive = true
			if c.run.quotaNative != nil {
				// A pending quota request keeps its exact old root and fingerprint.
				// Its already-pinned delta below must not pick up changed settings.
				c.request.System, c.fingerprint = previousRoot, c.binding.Fingerprint
			} else {
				c.binding.Fingerprint = c.fingerprint
			}
		}
	}
}

// checkContinuity decides whether the session can continue, and which earlier
// turns never reached it.
func (c *nativeCall) checkContinuity() {
	if c.origin == nil && c.kind == "codex" && c.run.native == nil && c.run.quotaNative == nil && !c.run.fallbackBootstrap && c.binding != nil && c.binding.State == nativeStateSuspect {
		c.conv.mu.Lock()
		history, durable := append([]Turn(nil), c.conv.turns...), c.conv.durable
		c.conv.mu.Unlock()
		if restored, gap := c.s.recoverRejectedCodexBootstrap(c.sessionID, c.binding, c.turn, history, durable, c.queue, c.fingerprint, c.cwd); restored != nil {
			c.binding, c.undispatched = restored, gap
		}
	}
	c.blocker = nativeResumeBlocker(c.binding, c.run.native, c.turn, c.prev, c.fingerprint, c.cwd)
	if c.origin != nil {
		c.blocker = importedResumeBlocker(c.origin, c.binding, c.run.native, c.turn, c.prev, c.fingerprint)
		c.integrationChanged = c.binding != nil && c.binding.Fingerprint != c.fingerprint
	}
	if c.blocker == "continuity" && c.run.native == nil && c.run.quotaNative == nil {
		if len(c.undispatched) == 0 {
			c.conv.mu.Lock()
			turns, durable := append([]Turn(nil), c.conv.turns...), c.conv.durable
			c.conv.mu.Unlock()
			// The archive is read outside the conversation lock.
			c.undispatched = nativeUndispatchedGap(c.binding, c.turn, turns, durable, c.queue, func(stopped Turn) bool {
				return c.s.nativeCallNeverDispatched(c.sessionID, c.binding.NativeID, stopped)
			})
		}
		if len(c.undispatched) != 0 {
			c.blocker = ""
		}
	}
	// A stopped recovery call that may have reached the CLI carried these
	// earlier turns too, and nothing proves that they arrived.
	if c.blocker == "" && c.run.native == nil && c.run.quotaNative == nil && len(c.binding.Carried) != 0 {
		if c.carried = nativeCarriedTurns(c.binding, c.history, c.queue); c.carried == nil {
			c.blocker = "history"
		}
	}
	if c.origin != nil && c.run.native == nil && c.run.quotaNative == nil && slices.Contains([]string{"suspect", "pending", "continuity", "history"}, c.blocker) {
		if missed, ok := importedGap(c.binding, c.turn, c.history); ok {
			c.blocker, c.undispatched, c.carried = "", missed, nil
			c.binding.State, c.binding.Carried = nativeStateClean, nil
			// Nothing proves that the failed call brought the instructions.
			c.binding.ReanchorRoot = true
		}
	}
	if c.run.fallbackBootstrap {
		c.blocker = "fallback"
		c.run.fallbackBootstrap = false
	}
	if c.blocker == "" && c.run.native == nil && c.run.quotaNative == nil && c.binding.ReconcileAfter != 0 {
		c.conv.mu.Lock()
		if c.binding.ReconcileAfter < c.turn.Number-1 && c.turn.Number-1 <= uint64(len(c.conv.turns)) {
			start := c.binding.ReconcileAfter
			// A recovered question boundary has a host question/answer that
			// the native session has not seen, unlike a completed boundary.
			if nativeInterruptedTurn(&c.conv.turns[start-1]) {
				start--
			}
			c.undispatched = append([]Turn(nil), c.conv.turns[start:c.turn.Number-1]...)
		}
		c.conv.mu.Unlock()
	}
	if !c.memoryActive && c.binding != nil && c.binding.MemoryActive && c.blocker == "" && c.run.quotaNative == nil {
		c.facts = nativeMemoryDisabledFacts
	}
}

// buildDelta collects the input that the session has not seen.
func (c *nativeCall) buildDelta() error {
	c.quotaPlan = c.run.quotaNative
	if c.quotaPlan != nil {
		if !c.quotaPlan.valid(c.binding, c.turn, c.fingerprint, c.cwd, c.original) || nativeInputUncertain(c.queue, c.turn.ID) {
			return quotaResumeError("native identity, context or delivery changed")
		}
		var err error
		c.delta, err = quotaRetryDelta(c.quotaPlan, c.original)
		if err != nil {
			return err
		}
		c.blocker = ""
	} else if c.blocker == "" {
		if c.run.native != nil {
			var ok bool
			if c.delta, ok = c.run.native.delta(c.original); !ok {
				c.blocker = "cursor"
			} else if c.facts != "" {
				// A native compaction may summarize away the exact evidence that
				// this turn already recalled. Restore only its validated memory,
				// without running another lookup or replaying user/tool input.
				if c.run.native.compacted && c.turn.Context != nil {
					recalled := make([]inference.Message, 0, len(c.turn.Context.Memory)+len(c.delta))
					for _, evidence := range c.turn.Context.Memory {
						recalled = append(recalled, memoryEvidenceMessage(evidence))
					}
					c.delta = append(recalled, c.delta...)
				}
				if c.run.native.compacted || sha256Hex([]byte(c.facts)) != c.run.native.factsSHA {
					c.delta = append([]inference.Message{nativeFactsMessage(c.facts)}, c.delta...)
				}
			}
		} else {
			// The turn's opening: its text and evidence, never the history the
			// session already holds.
			c.delta = append([]inference.Message(nil), c.original[c.start:]...)
			if c.facts != "" && (c.binding == nil || c.binding.MemoryFactsSHA256 != sha256Hex([]byte(c.facts))) {
				c.delta = append([]inference.Message{nativeFactsMessage(c.facts)}, c.delta...)
			}
			if len(c.delta) == 0 {
				c.blocker = "cursor"
			}
		}
	}
	if c.quotaPlan == nil && c.blocker == "" && c.plan != nil {
		if c.run.native == nil || c.run.native.planSHA != c.plan.SHA256 || c.run.native.compacted {
			// A native session retains the checklist between tool calls. Refresh
			// only at a new turn, a durable change or a compaction boundary;
			// runTools separately reconciles unfinished work before accepting a
			// final answer. Repeated reminders would become permanent history.
			c.delta = append([]inference.Message{c.plan.Full}, c.delta...)
		}
	}
	return nil
}

// addRecovery puts a note on every stopped turn before the new input.
func (c *nativeCall) addRecovery() error {
	if c.quotaPlan == nil && c.blocker == "" {
		if len(c.undispatched) != 0 {
			c.recoveryTurns = append([]Turn(nil), c.undispatched...)
		} else if c.run.native == nil && (c.binding.State == nativeStateInterrupted || c.binding.State == nativeStateUnsubmitted) {
			c.recoveryTurns = []Turn{*c.prev}
		}
		if len(c.recoveryTurns) != 0 {
			// The turns a stopped call carried precede its boundary.
			c.recoveryTurns = append(append([]Turn(nil), c.carried...), c.recoveryTurns...)
		}
	}
	if len(c.recoveryTurns) != 0 {
		notes := make([]inference.Message, 0, len(c.recoveryTurns))
		for _, stopped := range c.recoveryTurns {
			note, cleanup, err := c.s.nativeInterruptionMessage(c.ctx, c.sessionID, c.turn.Provider, c.turn.Mode, stopped)
			c.cleanups = append(c.cleanups, cleanup)
			if err != nil {
				return err
			}
			notes = append(notes, note)
		}
		c.delta = append(notes, c.delta...)
		c.recoveredDelta = true
	}
	return nil
}

// addHostUpdates adds the host rules that changed since the session last got them.
// A session that cannot continue is replaced by a new one here.
func (c *nativeCall) addHostUpdates() error {
	c.reanchor = c.quotaPlan == nil && c.blocker == "" && (c.kind == "agy" || c.origin != nil) && c.binding.ReanchorRoot
	compacted := c.run.native != nil && c.run.native.compacted
	// A session that started under an earlier Multidex root keeps its own
	// system text and continues. The complete current system reaches it once
	// as an update, and again whenever a compaction may have dropped that
	// update; a quota retry stays an immutable packet.
	c.rootUpdate = c.stableHostRoot && c.quotaPlan == nil && c.blocker == "" && staleNativeRoot(c.binding.HostRoot) &&
		(c.binding.HostRoot.DeliveredRootVersion != rootVersion || c.binding.HostRoot.Refresh || c.reanchor || compacted)
	if c.reanchor && c.origin == nil && !c.rootUpdate {
		c.delta = append([]inference.Message{nativeRootMessage(c.request.System)}, c.delta...)
		c.recoveryStart++
	}
	if c.origin != nil {
		if c.blocker != "" {
			return &Error{Code: "native_resume", Detail: "cannot safely resume imported native session: " + c.blocker + "; the external session has not been replaced"}
		}
		if c.integrationChanged || c.reanchor || c.rootUpdate {
			integration := c.request.System
			if c.rootUpdate {
				integration = c.currentSystem
			}
			c.delta = append([]inference.Message{importedNativeIntegration(integration)}, c.delta...)
			c.recoveryStart++
		}
		c.binding.Fingerprint = c.fingerprint
	} else if c.rootUpdate {
		c.delta = append([]inference.Message{nativeRootUpdateMessage(c.currentSystem)}, c.delta...)
		c.recoveryStart++
	}
	if c.legacyHostRules != "" && c.quotaPlan == nil && c.blocker == "" {
		c.delta = append(c.delta, nativeLivePolicyMessage(c.legacyHostRules))
	}
	if c.blocker != "" {
		c.run.native = nil
		c.delta = nil
		if c.binding == nil {
			c.binding = newNativeBinding(c.kind)
		}
		// A genuine identity/history change uses the current root for its new
		// session, not the older root retained only for safe continuation.
		c.request.System = c.currentSystem
		c.fingerprint = nativeFingerprintFor(c.tools, c.turn, c.request.System, c.target)
		c.binding.rotate(c.blocker, c.fingerprint, c.cwd, time.Now().UTC())
		c.binding.HostRoot = newNativeHostRoot(c.request.System, c.base)
		c.stableHostRoot = true
	}
	// A resumed CLI keeps its original system. Current host instructions are
	// delivered once per revision, and again after native compaction. A quota
	// retry is an immutable packet and must not pick up any mutable policy.
	c.profile = taskInstructionsFor(nil, c.turn)
	if c.quotaPlan == nil && c.blocker == "" && c.profile != nil && (c.binding.TaskInstructionsSHA256 != c.profile.SHA256 || c.binding.TaskInstructionsRefresh || compacted || c.reanchor) {
		c.delta = append(c.delta, taskInstructionsMessage(c.profile))
		c.profileDelivered = true
	}
	// Compare against the last delivered policy, not merely the immutable root:
	// a setting may return to its bootstrap value after an intervening override.
	// Reanchoring an identical root already delivers that current value.
	hostPolicyNeeded := c.request.System != c.currentSystem && (c.binding.HostRoot == nil || c.binding.HostRoot.HostSuffixSHA256 != c.hostSuffixSHA || c.binding.HostRoot.Refresh || c.reanchor || compacted) ||
		c.request.System == c.currentSystem && (compacted || c.binding.HostRoot != nil && (c.binding.HostRoot.Refresh || c.binding.HostRoot.HostSuffixSHA256 != "" && c.binding.HostRoot.HostSuffixSHA256 != c.hostSuffixSHA)) && !c.reanchor
	if c.rootUpdate {
		// The root update carries the complete current system, suffix included.
		c.hostPolicyDelivered = true
	} else if c.stableHostRoot && c.quotaPlan == nil && c.blocker == "" && (c.hostSuffix != "" || c.request.System != c.currentSystem) && hostPolicyNeeded {
		c.delta = append(c.delta, nativeHostPolicyMessage(c.hostSuffix))
		c.hostPolicyDelivered = true
	}
	return nil
}

// fitRecovery keeps the recovery input within what the CLI accepts.
func (c *nativeCall) fitRecovery() error {
	if c.recoveredDelta && c.blocker == "" {
		// Recovery includes its current request, memory, plan and host policy.
		// Check the actual combined payload; never discard a proven native
		// session just because protected reconciliation input is too large.
		oversized := nativeTranscriptBytes("", c.delta) > c.historyBudget()
		if c.kind == "codex" {
			oversized = inference.CodexDeltaCharacters(c.delta) > inference.CodexIntakeCharacters
		}
		if oversized {
			// Ordinary recovery stays byte-for-byte exact. Only after the whole
			// delta fails intake may proven settled receipts use durable refs.
			// Positions identify host notes; user-authored lookalikes are untouched.
			for index, stopped := range c.recoveryTurns {
				note, cleanup, err := c.s.nativeInterruptionMessageProjected(c.ctx, c.sessionID, c.turn.Provider, c.turn.Mode, stopped)
				c.cleanups = append(c.cleanups, cleanup)
				if err != nil {
					return err
				}
				position := c.recoveryStart + index
				if len(note.Content) < len(c.delta[position].Content) {
					c.delta[position] = note
				}
			}
		}
		if c.kind == "codex" {
			characters := inference.CodexDeltaCharacters(c.delta)
			if characters > inference.CodexIntakeCharacters {
				return &inference.CodexIntakeError{Characters: characters, Limit: inference.CodexIntakeCharacters}
			}
		} else if c.kind == "agy" && nativeTranscriptBytes("", c.delta) > agyIntakeBudget {
			return nativeAntigravityReconciliationError(nativeTranscriptBytes("", c.delta))
		}
	}
	return nil
}

// buildRequest describes the call to the CLI adapter.
func (c *nativeCall) buildRequest() {
	c.native = &inference.NativeSessionRequest{WorkDir: c.cwd, Label: nativeSessionLabel(c.sessionID)}
	if c.origin != nil {
		c.native.Imported, c.native.RequireResume, c.native.ImportID, c.native.ProfileID = true, true, c.origin.ID, c.origin.Descriptor.Ref.ProfileID
		c.native.ArtifactDir = filepath.Join(c.s.nativeRoot, "imports", c.sessionID)
	}
	c.steering = &nativeSteeringCall{ctx: c.ctx, route: FallbackRoute{Provider: c.request.Provider, Model: c.request.Model, Effort: c.request.Effort}}
	c.native.OnSteer = func(handle inference.NativeSteerer) { c.s.setNativeSteerer(c.conv, c.run, c.steering, handle) }
	c.native.OnQuestion = func(questionContext context.Context, question inference.NativeQuestionRequest) (inference.NativeQuestionResponse, error) {
		return c.s.askNativeQuestion(questionContext, c.conv, c.run, question)
	}
	if c.blocker == "" {
		c.native.Action, c.native.ID, c.native.Delta = inference.NativeActionResume, c.binding.NativeID, c.delta
		c.native.RequireResume = c.native.RequireResume || c.binding.ReconcileAfter != 0
	} else {
		c.native.Action = inference.NativeActionCreate
	}
	if c.quotaPlan != nil {
		if c.quotaPlan.ID == "" {
			c.native.Action = inference.NativeActionCreate
		} else {
			c.native.RetryBootstrap = c.quotaPlan.Bootstrap
			c.native.RequireResume = true
		}
	}
}

// historyBudget is how many bytes of history a new session of this model takes.
// The window comes from an earlier answer of the model; about 1.75 bytes of text
// for each of its tokens leave room for the CLI's own instructions, the answer and
// dense text. Every refusal for the length halves the rest.
func (c *nativeCall) historyBudget() int {
	if c.kind == "agy" {
		return agyIntakeBudget
	}
	window, refused := int64(defaultNativeWindow), 0
	for _, turn := range slices.Backward(c.history) {
		if turn.Number >= c.turn.Number {
			continue
		}
		if turn.State != "failed" || !nativePromptTooLong(turn.Error) {
			break
		}
		refused++
	}
	for _, turn := range slices.Backward(c.history) {
		if turn.Provider != c.turn.Provider || turn.Model != c.turn.Model {
			continue
		}
		if last := contextOccupancy([]Turn{turn}); last != nil && last.WindowTokens != nil && *last.WindowTokens > 0 {
			window = *last.WindowTokens
			break
		}
	}
	return max(int(window*7/4)>>refused, minNativeHistoryBudget)
}

// buildContext prepares the whole context, for a new session and for an adapter
// that has to start over inside a resume.
func (c *nativeCall) buildContext() error {
	// The whole context travels on a bootstrap and on a reseed inside a resume.
	// A public conversation may have outgrown what a new session takes by then.
	messages := c.original
	if c.facts != "" && c.quotaPlan == nil {
		messages = append(append([]inference.Message(nil), c.original...), nativeFactsMessage(c.facts))
	}
	retryBootstrap := c.quotaPlan != nil && c.quotaPlan.Bootstrap && c.quotaPlan.BootstrapPacket
	if retryBootstrap {
		messages = c.delta
	}
	fitStart := c.start
	if c.plan != nil && !retryBootstrap {
		// This exact snapshot is also available to a bootstrap/reseed. It is
		// current host data, so intake fitting cannot replace it with a
		// historical-content marker. Quota deltas above stay byte-identical to
		// their saved accepted/rejected input contract.
		fitStart = min(c.start, max(0, len(messages)-1))
		messages = withTaskPlanMessage(messages, c.plan.Full)
	}
	if c.legacyHostRules != "" && c.quotaPlan == nil {
		messages = append(append([]inference.Message(nil), messages...), nativeLivePolicyMessage(c.legacyHostRules))
	}
	if c.stableHostRoot && c.quotaPlan == nil {
		// Keep reseed/bootstrap ready with current host policy even when the
		// normal resume has already seen it. Never replay this full history on
		// a healthy resume. A reseed starts from the session's own system, so
		// it needs the current root as an update when that system predates it.
		if staleNativeRoot(c.binding.HostRoot) {
			messages = append(append([]inference.Message(nil), messages...), nativeRootUpdateMessage(c.currentSystem))
		} else if c.request.System != c.currentSystem {
			messages = append(append([]inference.Message(nil), messages...), nativeHostPolicyMessage(c.hostSuffix))
		}
		if c.request.System == c.currentSystem && (c.native.Action == inference.NativeActionCreate || c.reanchor) {
			c.hostPolicyDelivered = true // a bootstrap/reanchor actually delivers this root
		}
	}
	if c.kind != "codex" && !retryBootstrap { // Codex has a projection of its own below
		profileIndex := 0
		if c.target != nil {
			profileIndex++
		}
		if c.profile == nil {
			profileIndex = -1
		}
		messages, c.withheldMessages, c.withheldBytes = fitNativeBootstrap(c.request.System, messages, fitStart, c.historyBudget(), profileIndex)
	}
	c.request.Messages = messages
	if c.kind == "codex" {
		if c.quotaPlan == nil && c.origin == nil {
			c.conv.mu.Lock()
			history, durable := append([]Turn(nil), c.conv.turns...), c.conv.durable
			if last := len(history) - 1; last > 0 && history[last].ID == c.turn.ID {
				// Candidates mirror the assembler, which replays the working history.
				if prior, _, err := c.s.workingTurnsLocked(c.conv, history[:last]); err == nil {
					history = append(prior, history[last])
				}
			}
			checkpoint := cloneContextCheckpoint(c.conv.checkpoint)
			c.conv.mu.Unlock()
			if c.turn.Context == nil || c.turn.Context.Checkpoint == nil {
				checkpoint = nil
			} else if checkpoint == nil || checkpoint.View.ID != c.turn.Context.Checkpoint.ID {
				return &Error{Code: "context", Detail: "The pinned context checkpoint is unavailable; native input was not sent"}
			}
			projected, projection, projectionErr := projectCodexBootstrap(c.sessionID, history, durable, checkpoint, c.target, c.turn, c.request.System, messages, fitStart, c.tools)
			c.bootstrapProjection = projection
			if projection != nil {
				c.native.BootstrapMessages = projected
			}
			if projectionErr != nil && c.native.Action == inference.NativeActionCreate {
				return projectionErr
			}
		}
		characters := inference.CodexDeltaCharacters(c.native.Delta)
		if c.native.RetryBootstrap {
			characters = inference.CodexBootstrapCharacters(c.request.System, messages, c.tools)
		}
		if c.native.Action == inference.NativeActionResume && characters > inference.CodexIntakeCharacters {
			err := &inference.CodexIntakeError{Characters: characters, Limit: inference.CodexIntakeCharacters}
			if nativeUndeliveredTurnSafe(c.conv, c.run, c.turn.ID) {
				c.binding.State, c.binding.PendingTurnID = nativeStateUnsubmitted, c.turn.ID
				c.binding.ReanchorRoot = c.binding.ReanchorRoot || c.origin != nil
				if saveErr := c.s.saveNativeSlot(c.sessionID, c.slot, c.binding); saveErr != nil {
					return saveErr
				}
				return &Error{Code: "native_unsubmitted", Detail: "native input was not sent: " + err.Error()}
			}
			return err
		}
	}
	return nil
}

// markPending records the call before anything is sent, so that a crash leaves
// proof of what the session may have received.
func (c *nativeCall) markPending() error {
	if c.quotaPlan == nil && c.memoryActive {
		c.binding.MemoryActive = true
	}
	// A recovery delta carries input the session has not received yet; a call
	// refused before dispatch must leave the boundary it recovers from intact.
	c.undeliveredState = c.binding.State
	if c.quotaPlan == nil {
		// A quota retry keeps what its first attempt recorded.
		c.binding.Recovery = nil
		if c.recoveredDelta && c.binding.ReconcileAfter == 0 {
			// Saved with pending: after a crash or shutdown before dispatch,
			// restart recovery can still keep this boundary, and otherwise
			// knows which turns to send again.
			c.binding.Recovery = &nativeRecovery{From: c.undeliveredState, Turns: nativeTurnRefs(c.recoveryTurns)}
		}
	}
	c.binding.State, c.binding.PendingTurnID = nativeStatePending, c.turn.ID
	c.native.OnID = func(id string) error {
		if c.origin != nil && id != c.origin.Descriptor.Ref.ID {
			return &Error{Code: "native_resume", Detail: "provider returned a different session identity"}
		}
		if c.binding.NativeID != "" && c.binding.NativeID != id {
			// The provider reseeded: the recorded session could not continue.
			// The new one starts from the whole visible history instead.
			c.binding.retire("reseed", time.Now().UTC())
			c.binding.Generation++
			c.binding.Delivered = nil
			c.binding.Recovery, c.binding.Carried = nil, nil
		}
		c.binding.NativeID = id
		c.binding.State, c.binding.PendingTurnID = nativeStatePending, c.turn.ID
		return c.s.saveNativeSlot(c.sessionID, c.slot, c.binding)
	}
	if err := c.s.saveNativeSlot(c.sessionID, c.slot, c.binding); err != nil {
		return nativeSaveError(c.ctx, err)
	}
	return nil
}

// send runs the call and records what became of the session.
func (c *nativeCall) send() (inference.Result, error) {
	c.request.Native = c.native
	assembly := ContextAssembly{Strategy: "full/1"}
	if c.turn.Context != nil {
		assembly = *c.turn.Context
	}
	assembly.Native = &NativeContext{Kind: c.kind, BaseSHA256: sha256Hex([]byte(c.base)), Action: c.native.Action, NativeID: c.binding.NativeID, Generation: c.binding.Generation,
		Reason: c.blocker, DeltaMessages: len(c.delta), WithheldMessages: c.withheldMessages, WithheldBytes: c.withheldBytes, BootstrapProjection: c.bootstrapProjection}
	c.turn.Context = &assembly
	inputMark := currentRunInputMark(c.conv, c.run)
	result, err := c.s.completeArchived(c.ctx, c.conv, c.run, c.turn, c.request)
	// This also closes a handle from an adapter that failed before its normal
	// cleanup. It waits for the exact native delivery's local durable receipt.
	c.native.OnSteer(nil)
	if c.steering.failure != nil {
		err = c.steering.failure
	}
	additional := newRunInputs(c.conv, c.run, inputMark)
	if err == nil && len(additional) > 0 {
		materialized, cleanup, materializeErr := c.s.materializeAttachmentContext(c.ctx, c.sessionID, c.turn.Provider, c.turn.Mode, additional)
		cleanup()
		if materializeErr != nil {
			err = materializeErr
		} else {
			c.original = append(append([]inference.Message(nil), c.original...), materialized...)
		}
	}
	outcome := result.Native
	if c.origin != nil && outcome != nil && outcome.ID != c.origin.Descriptor.Ref.ID {
		err = &Error{Code: "native_resume", Detail: "native result belongs to a different external session"}
	}
	if outcome != nil {
		if outcome.Reseeded && outcome.ReseedReason != "" && len(c.binding.Retired) > 0 && c.binding.Retired[len(c.binding.Retired)-1].Reason == "reseed" {
			c.binding.Retired[len(c.binding.Retired)-1].Reason = outcome.ReseedReason
		}
		if outcome.Compacted && c.kind == "agy" {
			c.binding.ReanchorRoot = true
		}
		if outcome.Compacted && c.binding.HostRoot != nil {
			c.binding.HostRoot.Refresh = true
		}
	}
	quotaBootstrap := c.request.Messages
	if c.kind == "codex" && !c.native.RetryBootstrap && len(c.native.BootstrapMessages) != 0 && (c.native.Action == inference.NativeActionCreate || outcome != nil && outcome.Reseeded) {
		quotaBootstrap = c.native.BootstrapMessages
	}
	if retained, quotaErr := c.s.retainQuotaNative(c.ctx, c.sessionID, c.run, c.turn, c.slot, c.binding, c.native, c.original, quotaBootstrap, result, err, c.steering.uncertain || c.steering.failure != nil || len(additional) > 0); retained {
		return result, quotaErr
	} else {
		err = quotaErr
	}
	if err != nil || outcome == nil || (!outcome.ExitedCleanly && !outcome.RuntimeReusable) || c.steering.uncertain {
		return result, c.settleFailure(outcome, err)
	}
	c.settleSuccess(result)
	return result, nil
}

// settleFailure records a call whose effect on the session is not proven, and
// returns the error to report.
func (c *nativeCall) settleFailure(outcome *inference.NativeSessionResult, err error) error {
	// Stop a resident process before clearing the ownership marker used by
	// outer finalization. No conversation mutex is held across process I/O.
	if closer, ok := c.s.deps.Completer.(nativeRuntimeCloser); ok && c.binding.NativeID != "" {
		_ = closer.CloseNativeRuntime(c.binding.NativeID)
	}
	// The session may hold input the host dropped, or nothing of this call.
	c.run.native = nil
	c.binding.State, c.binding.PendingTurnID = nativeStateSuspect, ""
	recovery := c.binding.Recovery
	c.binding.Recovery = nil
	var intakeError *inference.CodexIntakeError
	var agyIntakeError *inference.AntigravityIntakeError
	var agyVersionError *inference.AntigravityVersionError
	// The adapter refused the input before launch: too large for the CLI's
	// intake, or an AGY too old to pin a managed turn's review boundary.
	ownedIntakeRejected := c.origin == nil && (c.kind == "codex" && errors.As(err, &intakeError) ||
		c.kind == "agy" && (errors.As(err, &agyIntakeError) || errors.As(err, &agyVersionError))) && c.native.Action == inference.NativeActionResume &&
		outcome != nil && outcome.Action == inference.NativeActionResume && !outcome.Reseeded && outcome.ID == c.native.ID && nativeUndeliveredTurnSafe(c.conv, c.run, c.turn.ID)
	if err != nil && outcome != nil && outcome.InputNotSent && (c.origin != nil && outcome.ID == c.origin.Descriptor.Ref.ID || ownedIntakeRejected) && !c.steering.uncertain && c.steering.failure == nil && c.ctx.Err() == nil {
		c.binding.State, c.binding.PendingTurnID = nativeStateUnsubmitted, c.turn.ID
		if c.recoveredDelta {
			// The refused call carried earlier undelivered turns as recovery
			// notes, so none of them arrived either. Keep their boundary:
			// the next resume recovers every turn since it, this one included
			// (nativeUndispatchedGap), instead of only this turn.
			c.binding.State, c.binding.PendingTurnID = c.undeliveredState, ""
		} else if recovery != nil {
			// A refused quota retry repeats notes its first attempt may have
			// delivered; nothing proves that either attempt did.
			c.binding.Carried = recovery.Turns
		}
		// A host-owned session already holds its root. Intake rejection did
		// not compact it; preserve an existing reanchor without adding one.
		c.binding.ReanchorRoot = c.binding.ReanchorRoot || c.origin != nil
		err = &Error{Code: "native_unsubmitted", Detail: "native input was not sent: " + err.Error()}
	}
	if c.ctx.Err() != nil && nativeCancellationOnly(err) && c.binding.NativeID != "" && !c.steering.uncertain {
		c.binding.State, c.binding.PendingTurnID = nativeStateInterrupted, c.turn.ID
		c.conv.mu.Lock()
		dispatched := c.run.fallbackDispatched
		c.conv.mu.Unlock()
		// Codex app-server records its launch and thread/resume as dispatches
		// before turn/start sends the input. Its positive receipt for this
		// resume of the same session still proves that nothing arrived.
		unsent := !dispatched || outcome != nil && outcome.InputNotSent && !outcome.Reseeded &&
			outcome.Action == c.native.Action && outcome.ID == c.native.ID
		if c.recoveredDelta && unsent && c.binding.ReconcileAfter == 0 && c.steering.failure == nil && nativeUndeliveredTurnSafe(c.conv, c.run, c.turn.ID) {
			// Stopped before the call reached the CLI, which carried earlier
			// undelivered turns as recovery notes: none of them arrived. Keep
			// their boundary, as for a refusal. The next resume recovers every
			// turn since it, this one included, since its sealed call archive
			// records no dispatch or that receipt (nativeUndispatchedGap). A
			// legacy Codex recovery keeps its boundary through ReconcileAfter.
			c.binding.State, c.binding.PendingTurnID = c.undeliveredState, ""
		} else if recovery != nil {
			// The call may have reached the CLI, which can still have been
			// stopped before it read its input: nothing proves that the turns
			// it carried arrived. The next resume sends their notes again
			// before this turn's own; a duplicate is marked as possibly unseen.
			c.binding.Carried = recovery.Turns
		}
	}
	if saveErr := c.s.saveNativeSlot(c.sessionID, c.slot, c.binding); saveErr != nil {
		c.s.keepUnsavedNative(c.sessionID, c.slot, c.binding, saveErr)
	}
	return err
}

// settleSuccess records that everything in the call reached the session.
func (c *nativeCall) settleSuccess(result inference.Result) {
	outcome := result.Native
	if c.reanchor {
		c.binding.ReanchorRoot = false
	}
	c.binding.ReconcileAfter = 0
	// The session answered: everything this call carried reached it.
	c.binding.Recovery, c.binding.Carried = nil, nil
	if c.quotaPlan == nil && c.profile != nil && (c.profileDelivered || c.native.Action == inference.NativeActionCreate || outcome.Reseeded) {
		c.binding.TaskInstructionsSHA256 = c.profile.SHA256
		c.binding.TaskInstructionsRefresh = false
	}
	if outcome.Compacted && c.profile != nil {
		c.binding.TaskInstructionsRefresh = true
	}
	if c.quotaPlan == nil {
		c.binding.MemoryActive = c.memoryActive
		// A compaction or reseed may drop the facts: the next turn sends them again.
		c.binding.MemoryFactsSHA256 = ""
		if c.facts != "" && !outcome.Compacted && !outcome.Reseeded {
			c.binding.MemoryFactsSHA256 = sha256Hex([]byte(c.facts))
		}
	}
	if c.stableHostRoot && c.quotaPlan == nil && staleNativeRoot(c.binding.HostRoot) && (c.rootUpdate || outcome.Reseeded) {
		// The update, or a reseed's bootstrap that carries it, reached the
		// session: later inputs need no other copy until a compaction.
		c.binding.HostRoot.DeliveredRootVersion = rootVersion
		c.hostPolicyDelivered = true
	}
	if c.stableHostRoot && c.quotaPlan == nil && c.hostPolicyDelivered {
		c.binding.HostRoot.HostSuffixSHA256 = c.hostSuffixSHA
		c.binding.HostRoot.Refresh = false
	}
	if c.binding.HostRoot != nil && outcome.Compacted {
		c.binding.HostRoot.Refresh = true
	}
	factsSHA := sha256Hex([]byte(c.facts))
	if c.quotaPlan != nil {
		// The retry deliberately used pinned context. Refresh mutable memory
		// preferences on the next ordinary continuation if one is needed.
		factsSHA = ""
	}
	c.run.native = &nativeCursor{kind: c.kind, sentLen: len(c.original), prefixSHA: messagesSHA256(c.original), lastReply: result.Text, factsSHA: factsSHA, planSHA: c.planSHA, compacted: outcome.Compacted}
	c.run.quotaNative = nil
	if saveErr := c.s.saveNativeSlot(c.sessionID, c.slot, c.binding); saveErr != nil {
		c.s.keepUnsavedNative(c.sessionID, c.slot, c.binding, saveErr)
	}
}
