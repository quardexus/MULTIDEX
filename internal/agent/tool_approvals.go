// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	phaseWaitingApproval = "waiting_approval"

	ApprovalAllow = "allow"
	ApprovalDeny  = "deny"

	maxApprovalArgsBytes  = 16 << 10
	maxApprovalNoteRunes  = 500
	maxDecidedApprovals   = 256
	MaxToolApprovalWait   = 25 * time.Second
	approvalNoLongerWaits = "this call no longer waits for a decision"
)

// ToolApproval is one call that waits for the owner's consent.
type ToolApproval struct {
	ID            string          `json:"id"`
	InstanceID    string          `json:"instance_id"`
	SessionID     string          `json:"session_id"`
	TurnID        string          `json:"turn_id"`
	StepID        string          `json:"step_id"`
	App           string          `json:"app"`
	Tool          string          `json:"tool"`
	Title         string          `json:"title"`
	SideEffects   string          `json:"side_effects"`
	Confirm       bool            `json:"confirm"`
	Consequence   string          `json:"consequence"`
	Args          json.RawMessage `json:"args"`
	ArgsTruncated bool            `json:"args_truncated,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
}

type ToolApprovalDecision struct {
	Decision string `json:"decision"`
	Note     string `json:"note,omitempty"`
}

type ToolApprovalReceipt struct {
	ID       string `json:"id"`
	Decision string `json:"decision"`
}

// ToolApprovalList is every call of one application's agents that waits now.
type ToolApprovalList struct {
	Revision  string         `json:"revision"`
	Approvals []ToolApproval `json:"approvals"`
}

type approvalWait struct {
	view   ToolApproval
	owner  AgentOwner
	path   []string // the calling conversation up to its instance
	ctx    context.Context
	done   chan struct{}
	answer ToolApprovalDecision // set before done closes
}

// toolApprovals keeps the waiting calls in memory only: after a restart nothing
// waits, and nothing was executed.
type toolApprovals struct {
	mu       sync.Mutex
	boot     string
	changes  map[AgentOwner]uint64
	changed  chan struct{} // closed and replaced at every change
	waiting  []*approvalWait
	answered []*approvalWait // the newest decisions, oldest first
}

func newToolApprovals() (*toolApprovals, error) {
	boot, err := newID()
	if err != nil {
		return nil, err
	}
	return &toolApprovals{boot: boot[:12], changes: map[AgentOwner]uint64{}, changed: make(chan struct{})}, nil
}

func (a *toolApprovals) changedLocked(owner AgentOwner) {
	a.changes[owner]++
	close(a.changed)
	a.changed = make(chan struct{})
}

func (a *toolApprovals) add(wait *approvalWait) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.waiting = append(a.waiting, wait)
	a.changedLocked(wait.owner)
}

// withdraw ends a wait that nobody decided.
func (a *toolApprovals) withdraw(wait *approvalWait) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if at := slices.Index(a.waiting, wait); at >= 0 {
		a.waiting = slices.Delete(a.waiting, at, at+1)
		a.changedLocked(wait.owner)
	}
}

// decide accepts one decision for a call of the conversation or its subagents.
func (a *toolApprovals) decide(sessionID, id string, answer ToolApprovalDecision) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	matches := func(wait *approvalWait) bool { return wait.view.ID == id && slices.Contains(wait.path, sessionID) }
	if at := slices.IndexFunc(a.waiting, matches); at >= 0 && a.waiting[at].ctx.Err() == nil {
		wait := a.waiting[at]
		a.waiting = slices.Delete(a.waiting, at, at+1)
		if a.answered = append(a.answered, wait); len(a.answered) > maxDecidedApprovals {
			a.answered = slices.Delete(a.answered, 0, 1)
		}
		wait.answer, wait.view = answer, ToolApproval{ID: id} // arguments are not kept
		close(wait.done)
		a.changedLocked(wait.owner)
		return nil
	}
	if at := slices.IndexFunc(a.answered, matches); at >= 0 {
		if a.answered[at].answer.Decision == answer.Decision {
			return nil
		}
		return &Error{Code: "conflict", Detail: "this call was already decided the other way"}
	}
	return &Error{Code: "not_found", Detail: approvalNoLongerWaits}
}

func (a *toolApprovals) viewsLocked(matches func(*approvalWait) bool) []ToolApproval {
	views := []ToolApproval{}
	for _, wait := range a.waiting {
		if matches(wait) {
			views = append(views, wait.view)
		}
	}
	return views
}

func (a *toolApprovals) under(sessionID string) []ToolApproval {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.viewsLocked(func(wait *approvalWait) bool { return slices.Contains(wait.path, sessionID) })
}

func (a *toolApprovals) owned(owner AgentOwner) (ToolApprovalList, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return ToolApprovalList{Revision: fmt.Sprintf("%s-%d", a.boot, a.changes[owner]),
		Approvals: a.viewsLocked(func(wait *approvalWait) bool { return wait.owner == owner })}, a.changed
}

func (s *Service) ToolApprovals(id string) ([]ToolApproval, error) {
	if _, err := s.lookup(id); err != nil {
		return nil, err
	}
	return s.approvals.under(id), nil
}

// WaitToolApprovals lists the waiting calls of all agents of an application. It
// answers at once unless the caller already holds the current revision.
func (s *Service) WaitToolApprovals(ctx context.Context, owner AgentOwner, revision string, wait time.Duration) (ToolApprovalList, error) {
	timer := time.NewTimer(min(max(wait, 0), MaxToolApprovalWait))
	defer timer.Stop()
	for expired := false; ; {
		list, changed := s.approvals.owned(owner)
		if expired || list.Revision != revision {
			return list, nil
		}
		select {
		case <-changed:
		case <-timer.C:
			expired = true
		case <-ctx.Done():
			return ToolApprovalList{}, ctx.Err()
		case <-s.ctx.Done():
			return ToolApprovalList{}, &Error{Code: "closed", Detail: "conversation service is closed"}
		}
	}
}

// DecideToolApproval answers one waiting call. The decision covers only it.
func (s *Service) DecideToolApproval(id, approvalID string, answer ToolApprovalDecision) (ToolApprovalReceipt, error) {
	if answer.Decision != ApprovalAllow && answer.Decision != ApprovalDeny {
		return ToolApprovalReceipt{}, &Error{Code: "invalid", Detail: `decision must be "allow" or "deny"`}
	}
	if answer.Note = strings.TrimSpace(answer.Note); !utf8.ValidString(answer.Note) || utf8.RuneCountInString(answer.Note) > maxApprovalNoteRunes {
		return ToolApprovalReceipt{}, &Error{Code: "invalid", Detail: fmt.Sprintf("a note is at most %d characters", maxApprovalNoteRunes)}
	}
	if s.isClosed() {
		return ToolApprovalReceipt{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if err := s.approvals.decide(id, approvalID, answer); err != nil {
		return ToolApprovalReceipt{}, err
	}
	return ToolApprovalReceipt{ID: approvalID, Decision: answer.Decision}, nil
}

// approvalArgs clips large arguments for display; the call keeps the exact ones.
func approvalArgs(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return json.RawMessage("{}"), false
	}
	if len(raw) <= maxApprovalArgsBytes {
		return raw, false
	}
	text, _ := clipUTF8(string(raw), maxApprovalArgsBytes)
	clipped, _ := json.Marshal(text)
	return clipped, true
}

// awaitApproval holds a call until the owner decides, without a time limit. A
// stopped turn or a closing service ends the wait, and the call does not run.
func (s *Service) awaitApproval(ctx context.Context, conv *conversation, scope CallScope, target ToolTarget) (ToolApprovalDecision, error) {
	_, path, err := s.policyRoot(conv)
	if err != nil {
		return ToolApprovalDecision{}, err
	}
	id, err := newID()
	if err != nil {
		return ToolApprovalDecision{}, err
	}
	args, clipped := approvalArgs(target.Args)
	wait := &approvalWait{owner: metaAgentOwner(conv.meta), path: path, ctx: ctx, done: make(chan struct{}), view: ToolApproval{
		ID: "approval-" + id, InstanceID: path[len(path)-1], SessionID: scope.SessionID, TurnID: scope.TurnID, StepID: scope.StepID,
		App: target.App, Tool: target.Tool, Title: target.Title, SideEffects: target.SideEffects, Confirm: target.Confirm, Consequence: target.Consequence,
		Args: args, ArgsTruncated: clipped, CreatedAt: time.Now().UTC()}}
	s.showPhase(conv, scope.TurnID, phaseWaitingApproval)
	defer s.showPhase(conv, scope.TurnID, "tool")
	s.approvals.add(wait)
	select {
	case <-ctx.Done():
	case <-wait.done:
	}
	s.approvals.withdraw(wait)
	if err := ctx.Err(); err != nil {
		return ToolApprovalDecision{}, err
	}
	return wait.answer, nil
}

func (s *Service) showPhase(conv *conversation, turnID, phase string) {
	conv.mu.Lock()
	run := conv.active
	conv.mu.Unlock()
	if run != nil && run.id == turnID {
		s.update(conv, run, func(_ *Turn, live *LiveState) { live.Phase = phase })
	}
}
