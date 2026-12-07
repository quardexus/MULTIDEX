// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/inference"
)

const memoryOperationSubmission = "submitted_content"
const memorySubmissionSystem = "Host-owned Smart Memory submission controller. This context never runs a model; its durable system turn owns only the isolated memory workers."

// MemorySubmissionRequest supplies data, not a chat message or a provider route.
type MemorySubmissionRequest struct {
	RequestID string `json:"request_id"`
	Content   string `json:"content"`
}

// The ordinary worker journal retains a real durable parent turn. Its hidden
// controller is distinct from the public session whose store and route we fence.
type memorySubmissionOwner struct {
	SessionID      string `json:"session_id"`
	TurnID         string `json:"turn_id"`
	StepID         string `json:"step_id"`
	TargetRevision uint64 `json:"target_revision"`
	Effort         string `json:"effort,omitempty"`
}

func validateMemorySubmission(record memoryOperationRecord) error {
	if record.View.Trigger != memoryOperationSubmission {
		if record.Submission != nil {
			return fmt.Errorf("memory submission binding belongs to another trigger")
		}
		return nil
	}
	sub := record.Submission
	if sub == nil || !sessionName.MatchString(sub.SessionID) || sub.SessionID == record.View.SessionID ||
		!strings.HasPrefix(sub.TurnID, "turn-") || !legacyIDPattern.MatchString(sub.StepID) ||
		sub.TurnID != record.View.ParentTurnID || sub.StepID != record.View.ParentStepID ||
		record.View.Mode != memoryAutoToolsMode || record.View.Kind != "record" || record.Request.Content == "" ||
		record.Source != nil || len(record.Context) != 0 || record.Scope != (HistoryScope{}) ||
		!validWorkerText(sub.Effort, 32, false) || strings.TrimSpace(sub.Effort) != sub.Effort {
		return fmt.Errorf("memory submission owner or explicit content differs")
	}
	return nil
}

func memoryWorkerScope(record memoryOperationRecord) CallScope {
	mode := record.View.Mode
	if mode == "" {
		mode = memoryToolsMode
	}
	scope := CallScope{SessionID: record.View.SessionID, TurnID: record.View.ParentTurnID, StepID: record.View.ParentStepID, Mode: mode}
	if sub := record.Submission; sub != nil {
		scope.SessionID, scope.TurnID, scope.StepID = sub.SessionID, sub.TurnID, sub.StepID
	}
	return scope
}

func memoryOperationRequestKey(view MemoryOperationView) string {
	parent := view.ParentTurnID
	if view.Trigger == memoryOperationSubmission {
		parent = memoryOperationSubmission
	}
	return view.SessionID + "\n" + parent + "\n" + view.RequestID
}

// Worker recovery reads the existing submission journal without initializing
// Smart Memory or granting this controller a generic delegation authority.
// The caller holds controller.mu; public target metadata is immutable.
func (s *Service) validateRestoredMemorySubmissionWorker(controller *conversation, worker workerRecord) error {
	internal := controller.meta.Internal
	if internal == nil || internal.Kind != "memory_submission" {
		return nil
	}
	var record memoryOperationRecord
	if err := s.memory.disk.readJSON(filepath.Join(s.memory.disk.root, "operations", internal.MemoryOperationID+".json"), &record); err != nil {
		return fmt.Errorf("memory submission journal is unavailable: %w", err)
	}
	record.Request.Kind, record.Request.Trigger = record.View.Kind, record.View.Trigger
	if err := validateMemoryOperation(record, internal.MemoryOperationID); err != nil {
		return err
	}
	target, err := s.lookup(internal.ParentSessionID)
	if err != nil || target.meta.Internal != nil || metaAgentOwner(target.meta) != metaAgentOwner(controller.meta) || !memorySubmissionControllerReadyLocked(controller, record) {
		return fmt.Errorf("memory submission controller owner differs")
	}
	scope := memoryWorkerScope(record)
	if worker.View.ParentSessionID != scope.SessionID || worker.View.ParentTurnID != scope.TurnID || worker.View.ParentStepID != scope.StepID ||
		worker.Request.Purpose != memoryRecordPurpose || worker.Request.ToolScope != workerToolScopeNone ||
		worker.View.Provider != record.View.Provider || worker.View.Model != record.View.Model ||
		!memoryWorkerRequestIDs(record.View.ID)[worker.View.RequestID] {
		return fmt.Errorf("worker is not owned by the exact memory submission")
	}
	return nil
}

// Called with the controller mutex held. The public session mutex is never
// taken here: selected reads and commit hold it before checking the controller.
func memorySubmissionControllerReadyLocked(controller *conversation, record memoryOperationRecord) bool {
	sub := record.Submission
	if sub == nil || controller.meta.ID != sub.SessionID || controller.storageError != "" || controller.active != nil ||
		controller.meta.Mode != memoryAutoToolsMode || controller.meta.System != memorySubmissionSystem || len(controller.turns) != 1 {
		return false
	}
	internal := controller.meta.Internal
	if internal == nil || internal.Kind != "memory_submission" || internal.MemoryOperationID != record.View.ID ||
		internal.ParentSessionID != record.View.SessionID || internal.RequestID != record.View.RequestID {
		return false
	}
	turn := controller.turns[0]
	return turn.ID == sub.TurnID && turn.Number == 1 && turn.Revision == 1 && controller.durable == 1 &&
		turn.RequestID == record.View.RequestID && turn.State == "completed" && turn.Text == "" && turn.Output == "" &&
		turn.CompletionID == "" && len(turn.Steps) == 0 && turn.Provider == record.View.Provider && turn.Model == record.View.Model && turn.Effort == sub.Effort
}

// The target mutex is held by the normal memory selected-read/commit fences.
func (s *Service) memoryOperationOwnerReadyLocked(target *conversation, record memoryOperationRecord) bool {
	if record.Submission == nil {
		_, ready := memoryRecordOwnerLocked(target, memoryWorkerScope(record), record.Request, true)
		return ready
	}
	if target.meta.ID != record.View.SessionID || target.meta.Internal != nil || target.legacy != nil || target.storageError != "" ||
		target.active != nil || target.revision != record.Submission.TargetRevision || target.durable != target.revision {
		return false
	}
	controller, err := s.lookup(record.Submission.SessionID)
	if err != nil || metaAgentOwner(controller.meta) != metaAgentOwner(target.meta) {
		return false
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	return memorySubmissionControllerReadyLocked(controller, record)
}

func (s *Service) memoryOperationScope(view MemoryOperationView) CallScope {
	s.memory.mu.Lock()
	record, ok := s.memory.operations[view.ID]
	s.memory.mu.Unlock()
	if ok && record.View.SessionID == view.SessionID {
		return memoryWorkerScope(record)
	}
	return CallScope{SessionID: view.SessionID, TurnID: view.ParentTurnID, StepID: view.ParentStepID, Mode: view.Mode}
}

// StartMemorySubmission never starts the parent conversation. Its two workers
// use the normal queue, isolated adapters, durable journal and commit fences.
func (s *Service) StartMemorySubmission(ctx context.Context, owner AgentOwner, sessionID string, input MemorySubmissionRequest) (MemoryOperationView, error) {
	if err := s.AuthorizeSession(owner, sessionID); err != nil {
		return MemoryOperationView{}, err
	}
	request, hash, err := normalizeMemoryOperationRequest(MemoryOperationRequest{RequestID: input.RequestID, Kind: "record", Trigger: memoryOperationSubmission, Content: input.Content})
	if err != nil || strings.TrimSpace(input.Content) == "" {
		if err == nil {
			err = &Error{Code: "invalid", Detail: "memory recording requires nonempty content"}
		}
		return MemoryOperationView{}, err
	}
	if err := ctx.Err(); err != nil {
		return MemoryOperationView{}, err
	}
	if !s.memoryEnabledWithoutInitialization() {
		return MemoryOperationView{}, &Error{Code: "unavailable", Detail: "Smart Memory is disabled"}
	}
	target, err := s.lookup(sessionID)
	if err != nil {
		return MemoryOperationView{}, err
	}
	s.ensureConversationRecovery(sessionID)
	s.load(target)
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return MemoryOperationView{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if err := s.AuthorizeSession(owner, sessionID); err != nil {
		return MemoryOperationView{}, err
	}
	target.writes.Lock()
	defer target.writes.Unlock()
	target.mu.Lock()
	if target.meta.Internal != nil || target.legacy != nil || target.storageError != "" || target.pendingWrite != nil {
		target.mu.Unlock()
		return MemoryOperationView{}, &Error{Code: "read_only", Detail: "memory submission requires a writable public conversation"}
	}
	revision := target.revision
	busy := target.active != nil
	s.loadComposerRouteLocked(target)
	composer := cloneComposerRoute(target.composerRoute)
	composerError := target.composerRouteError
	instance := cloneInstanceSpec(target.meta.Instance)
	var previous Turn
	if len(target.turns) != 0 {
		previous = executionTurn(target.turns[len(target.turns)-1])
	}
	target.mu.Unlock()
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	enabled, err := s.memory.reconcilePreferenceLocked()
	if err != nil {
		return MemoryOperationView{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if !enabled {
		return MemoryOperationView{}, &Error{Code: "unavailable", Detail: "Smart Memory is disabled"}
	}
	// Session-wide submission identities survive subsequent turns and restarts.
	for _, old := range s.memory.operations {
		if old.View.SessionID == sessionID && old.View.Trigger == memoryOperationSubmission && old.View.RequestID == request.RequestID {
			if old.RequestSHA256 != hash {
				return MemoryOperationView{}, &Error{Code: "conflict", Detail: "memory request_id belongs to different content"}
			}
			view := cloneMemoryOperation(old.View)
			view.Replayed = true
			return view, nil
		}
	}
	if busy {
		return MemoryOperationView{}, &Error{Code: "busy", Detail: "memory submission requires an idle conversation; retry the same request after it finishes"}
	}
	if composerError != "" {
		return MemoryOperationView{}, &Error{Code: "storage", Detail: composerError}
	}
	s.memory.retainOperationsIfDueLocked(time.Now().UTC())
	active := 0
	for _, old := range s.memory.operations {
		if !memoryOperationTerminal(old.View.State) {
			active++
		}
	}
	if active >= maxActiveMemoryOperations {
		return MemoryOperationView{}, &Error{Code: "busy", Detail: "memory operation queue is full"}
	}
	store, err := s.memory.storeForSessionLocked(sessionID)
	if err != nil {
		return MemoryOperationView{}, err
	}
	snapshot, err := store.Snapshot(sessionID)
	if err != nil {
		return MemoryOperationView{}, err
	}
	provider, model, effort := previous.Provider, previous.Model, previous.Effort
	if instance != nil && instance.Provider != "" {
		provider, model, effort = instance.Provider, instance.Model, instance.Effort
	}
	if composer != nil && composer.Provider != "" {
		provider, model, effort = composer.Provider, composer.Model, composer.Effort
	}
	if snapshot.Dialog != nil && snapshot.Dialog.Route.Provider != "" {
		route := snapshot.Dialog.Route
		if provider != route.Provider || model != route.Model {
			effort = ""
		}
		provider, model = route.Provider, route.Model
	}
	if provider == "" {
		return MemoryOperationView{}, &Error{Code: "conflict", Detail: "select a memory route or configure the instance provider before recording content"}
	}
	if detail := memoryProviderError(provider); detail != "" {
		return MemoryOperationView{}, &Error{Code: "unavailable", Detail: detail}
	}
	if err := ctx.Err(); err != nil {
		return MemoryOperationView{}, err
	}
	base := snapshot
	if base.Dialog == nil || base.Dialog.Route.Provider == "" {
		base, err = s.initializeMemoryRouteLocked(sessionID, "", provider, model)
		if err != nil {
			return MemoryOperationView{}, err
		}
	}
	tree, err := store.selectionTree()
	if err != nil {
		return MemoryOperationView{}, err
	}
	operationSuffix, err := newID()
	if err != nil {
		return MemoryOperationView{}, err
	}
	controllerSuffix, err := newID()
	if err != nil {
		return MemoryOperationView{}, err
	}
	turnSuffix, err := newID()
	if err != nil {
		return MemoryOperationView{}, err
	}
	now := time.Now().UTC()
	sub := &memorySubmissionOwner{SessionID: "chat-" + controllerSuffix, TurnID: "turn-" + turnSuffix, StepID: "memory-submission-" + operationSuffix, TargetRevision: revision, Effort: effort}
	view := MemoryOperationView{ID: "memory-" + operationSuffix, SessionID: sessionID, ParentTurnID: sub.TurnID, ParentStepID: sub.StepID,
		RequestID: request.RequestID, Kind: "record", Trigger: memoryOperationSubmission, Mode: memoryAutoToolsMode, State: "queued",
		Provider: base.Dialog.Route.Provider, Model: base.Dialog.Route.Model, EnableEpoch: s.memory.epoch, Base: base, Jobs: []WorkerView{}, CreatedAt: now, Durable: true}
	record := memoryOperationRecord{Schema: memoryOperationSchema, Request: request, RequestSHA256: hash, Selection: memorySelectionBindings(tree), TreeComplete: tree.Complete, View: view, Submission: sub}
	record = memoryFitSelection(record)
	if err := s.memory.disk.saveOperation(record); err != nil {
		return MemoryOperationView{}, &Error{Code: "storage", Detail: err.Error()}
	}
	s.memory.operations[view.ID] = record
	s.memory.done[view.ID] = make(chan struct{})
	meta := sessionMeta{Schema: toolsSessionSchema, ID: sub.SessionID, Mode: memoryAutoToolsMode, System: memorySubmissionSystem, Owner: &owner, CreatedAt: now,
		Internal: &InternalSession{Kind: "memory_submission", MemoryOperationID: view.ID, ParentSessionID: sessionID, RequestID: request.RequestID}}
	turn := Turn{ID: sub.TurnID, Number: 1, RequestID: request.RequestID, Mode: memoryAutoToolsMode, Provider: view.Provider, Model: view.Model, Effort: effort,
		State: "completed", Revision: 1, RequestedProfile: inference.ProfileAgent, AcceptedAt: now, FinishedAt: &now}
	err = s.store.createInternal(meta)
	if err == nil {
		err = s.store.save(sub.SessionID, turn)
	}
	if err != nil {
		record.View.State, record.View.Error, record.View.FinishedAt = "failed", "memory submission controller could not be persisted: "+err.Error(), &now
		if saveErr := s.memory.disk.saveOperation(record); saveErr != nil {
			record.View.Durable = false
			record.View.Error += "; " + saveErr.Error()
		}
		s.memory.operations[view.ID] = record
		s.memory.signalLocked(view.ID)
		return cloneMemoryOperation(record.View), &Error{Code: "storage", Detail: record.View.Error}
	}
	s.mu.Lock()
	s.sessions[sub.SessionID] = &conversation{meta: meta, loaded: true, turns: []Turn{turn}, revision: 1, durable: 1}
	s.mu.Unlock()
	go s.executeMemoryOperation(view.ID)
	return cloneMemoryOperation(view), nil
}

// CancelMemorySubmission is idempotent and cancels only this submission's
// workers. A published commit wins the race and remains a completed receipt.
func (s *Service) CancelMemorySubmission(ctx context.Context, owner AgentOwner, sessionID, operationID string) (MemoryOperationView, error) {
	if err := s.AuthorizeSession(owner, sessionID); err != nil {
		return MemoryOperationView{}, err
	}
	if err := ctx.Err(); err != nil {
		return MemoryOperationView{}, err
	}
	s.ensureMemoryWorkerRecovery(sessionID)
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return MemoryOperationView{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	target, err := s.lookup(sessionID)
	if err != nil {
		return MemoryOperationView{}, err
	}
	target.writes.Lock()
	s.memory.mu.Lock()
	_, err = s.memory.reconcilePreferenceLocked()
	record, ok := s.memory.operations[operationID]
	if err == nil && (!ok || record.View.SessionID != sessionID || record.Submission == nil) {
		err = &Error{Code: "not_found", Detail: "memory submission not found"}
	}
	if err == nil && !memoryOperationTerminal(record.View.State) {
		now := time.Now().UTC()
		if record.View.State == "committing" && record.Prepared != nil {
			var store *MemoryStore
			store, err = s.memory.storeForSessionLocked(sessionID)
			if err == nil {
				var receipt MemoryCommitReceipt
				var found bool
				receipt, found, err = store.ResolveCommit(record.Prepared.Commit)
				if err == nil && found {
					record.View.State, record.View.Commit, record.View.FinishedAt = "completed", &receipt, &now
				}
			}
		}
		if err == nil && record.View.State != "completed" {
			record.View.State, record.View.Error, record.View.FinishedAt = "cancelled", "memory submission was cancelled", &now
		}
		if err == nil {
			err = s.memory.disk.saveOperation(record)
		}
		if err == nil {
			s.memory.operations[operationID] = record
			s.memory.signalLocked(operationID)
		}
	}
	s.memory.mu.Unlock()
	target.writes.Unlock()
	if err != nil {
		return MemoryOperationView{}, err
	}
	if record.View.State != "completed" {
		for _, event := range s.stopCancelledMemoryWorkers([]MemoryOperationView{record.View}, "memory_submission_cancelled") {
			s.publishWorker(event)
		}
	}
	s.publishMemoryOperation(record.View)
	return s.projectMemoryOperationJobs(cloneMemoryOperation(record.View)), nil
}
