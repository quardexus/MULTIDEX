// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"slices"
	"strings"

	"github.com/quardexus/multidex/internal/inference"
)

const taskPlanReviewPrefix = "[Multidex final plan reconciliation]\n"

const taskPlanReviewNotice = taskPlanReviewPrefix + `You are about to end your response, but the existing durable plan still has unfinished steps. This check applies only to that active, unfinished plan. Inspect the already available receipts and distinguish three cases: a genuine blocker prevents progress, verified work is missing its plan status update, or planned work still needs to be done. For a blocker, retain the unfinished steps and explain it truthfully. For stale statuses, call plan.update to mark only the verified work completed. For work that can be done now, continue it and update the plan after progress. If the final step is verification or reporting and this answer already delivers that verified result, mark it completed now instead of leaving it in_progress. Do not repeat completed actions, restart the task or invent work outside the plan's authorized scope.
Mark a step completed only when its result is verified. Mark all steps completed only when the task is actually finished; use steps:[] only when the plan was cancelled or replaced. If work remains blocked, paused, or outside this answer's scope, retain pending/in_progress steps and explain the unresolved work. For this reconciliation, an unchanged checklist with a truthful status/blocker explanation is allowed. A native/private checklist does not update the Multidex plan.
Once the plan is completed or cleared, it has no further active role. Do not reopen or recheck it unless the user reopens the task. This is a bounded host review, not a new user task or permission to bypass tool limits. Use saved evidence; do not invent success to dismiss the plan.`

// The review budget belongs to the accepted turn, including steering, fallback
// and quota continuation. A provider ignoring the notice cannot make a loop,
// and the host never manufactures a successful plan receipt on its behalf.
type planReconciliation struct {
	attempted bool
	pending   bool
	afterStep int
	candidate string
	completed map[string]bool
}

func (p *planReconciliation) save(loop *quotaToolLoop) {
	loop.PlanReviewAttempted, loop.PlanReviewPending, loop.PlanReviewAfterStep = p.attempted, p.pending, p.afterStep
	loop.PlanReviewCandidate = p.candidate
}

func (p *planReconciliation) restore(loop *quotaToolLoop, conv *conversation, run *activeTurn) {
	p.attempted, p.pending, p.afterStep = loop.PlanReviewAttempted, loop.PlanReviewPending, loop.PlanReviewAfterStep
	p.candidate = loop.PlanReviewCandidate
	if p.attempted {
		p.rememberCompleted(conv, run)
	}
}

func (p *planReconciliation) rememberCompleted(conv *conversation, run *activeTurn) {
	p.completed = map[string]bool{}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run {
		return
	}
	steps := conv.turns[len(conv.turns)-1].Steps
	before := min(p.afterStep, len(steps))
	if slices.ContainsFunc(steps[before:], changedWork) {
		return // a build or a test may run again after new work
	}
	for _, step := range steps[:before] {
		if step.Request != nil && step.Request.Name != "plan.update" && step.Request.Name != "activity.set" && step.State == "completed" && step.Revision > 0 && step.Revision <= conv.durable && step.Receipt != nil && step.Receipt.OK && !step.Receipt.MayHaveExecuted && step.Intent != nil && toolStepMayMutate(step) {
			p.completed[normalizedToolRequest(*step.Request)] = true
		}
	}
}

// Only reconstructed context needs the pending notice reattached. Exact quota
// input already contains it and must remain byte-for-byte unchanged.
func (p *planReconciliation) withPendingNotice(messages []inference.Message) []inference.Message {
	if !p.pending {
		return p.withCandidate(messages)
	}
	for _, message := range messages {
		// A quota checkpoint can carry the previous release's exact wording.
		// Keep its accepted input intact rather than appending a second review.
		if message.Role == "user" && strings.HasPrefix(message.Content, taskPlanReviewPrefix) {
			return messages
		}
	}
	messages = p.withCandidate(messages)
	return append(messages, inference.Message{Role: "user", Content: taskPlanReviewNotice})
}

func (p *planReconciliation) withCandidate(messages []inference.Message) []inference.Message {
	if p.candidate == "" {
		return messages
	}
	if len(messages) > 0 && messages[len(messages)-1].Role == "assistant" && messages[len(messages)-1].Content == p.candidate {
		return messages
	}
	candidate := inference.Message{Role: "assistant", Content: p.candidate}
	if !p.pending {
		// A settled review is prior evidence, not the latest turn input.
		// Rebuilt contexts keep the newest user/tool observation last.
		return withTaskPlanMessage(messages, candidate)
	}
	return append(messages, candidate)
}

// A newly accepted user correction takes precedence over the internal review.
// Keep its spent budget, but do not carry a review-only replay prohibition into
// a new explicit instruction to repeat or change work.
func (p *planReconciliation) userInput() {
	p.pending, p.candidate, p.completed = false, "", nil
}

func (p *planReconciliation) observePlanReceipt(conv *conversation, run *activeTurn, stepID string) {
	if !p.pending {
		return
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active == run {
		plan := projectPlan(conv.turns, conv.durable)
		if plan != nil && plan.TurnID == run.id && plan.StepID == stepID {
			p.pending, p.completed = false, nil
		}
	}
}

func activeTaskPlan(plan *Plan) bool {
	if plan != nil {
		for _, step := range plan.Steps {
			if step.Status != "completed" {
				return true
			}
		}
	}
	return false
}

// A progress receipt is not a final reconciliation. In particular, the last
// host action can set "Report the result" in_progress and the next generation
// can finish it without another host tool (or use native/private tools). Always
// challenge an active checklist at the final boundary. The caller spends at
// most one review per accepted turn and preserves truthful unresolved plans.
func needsTaskPlanReview(conv *conversation, run *activeTurn, mode string) (int, bool) {
	if run == nil || !hasAutomaticMemory(mode) {
		return 0, false
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if conv.active != run || conv.live.Stopping || run.cause != "" || conv.storageError != "" || systemWorker(conv.meta) {
		return 0, false
	}
	plan := projectPlan(conv.turns, conv.durable)
	if !activeTaskPlan(plan) {
		return 0, false
	}
	return len(conv.turns[len(conv.turns)-1].Steps), true
}
