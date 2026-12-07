// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type memoryRuntime struct {
	// Testable host budget; zero uses the production automatic recall limit.
	automaticRecallTimeout time.Duration
	mu                     *sync.Mutex
	preference             MemoryPreference
	directory              string
	conversationDirectory  string
	initialized            bool
	enabled                bool
	epoch                  uint64
	store                  *MemoryStore
	sessionOwner           func(string) (AgentOwner, error)
	sessionDeleted         func(string) bool
	ownerStores            map[AgentOwner]*MemoryStore
	disk                   *memoryRuntimeStore
	operations             map[string]memoryOperationRecord
	done                   map[string]chan struct{}
	automatic              map[string]bool
	automaticPending       map[string]Turn
	closed                 bool
	operationsRetainedAt   time.Time
	// Background regrouping of crowded folders (memory_regroup.go).
	regroup memoryRegroupRuntime
}

const (
	// An operation receipt is forgotten only when it is finished with a
	// durably saved result, is not a submission, committed no note change,
	// finished longer ago than this, and is not among its session's newest.
	memoryOperationRetentionAge    = 30 * 24 * time.Hour
	memoryOperationsKeptPerSession = 100 // the ListMemoryOperations page limit
	memoryOperationRetentionEvery  = time.Hour
	// Close lets background generation removal finish for this long; a later
	// sweep finishes whatever a stop interrupts.
	memoryJanitorCloseWait = 2 * time.Second
)

var memoryRuntimeLocks sync.Map

func newMemoryRuntime(preference MemoryPreference, directory string) (*memoryRuntime, error) {
	if directory == "" {
		return nil, fmt.Errorf("memory directory is required")
	}
	disk, err := newMemoryRuntimeStore(directory)
	if err != nil {
		return nil, err
	}
	lock, _ := memoryRuntimeLocks.LoadOrStore(strings.ToLower(disk.root), &sync.Mutex{})
	return &memoryRuntime{mu: lock.(*sync.Mutex), preference: preference, directory: directory, disk: disk, operations: map[string]memoryOperationRecord{},
		done: map[string]chan struct{}{}, automatic: map[string]bool{}, automaticPending: map[string]Turn{}}, nil
}

func (s *Service) validateMemoryOwner(sessionID string, allowEmpty bool) error {
	if sessionID == "" && allowEmpty {
		return nil
	}
	if !sessionName.MatchString(sessionID) {
		return &Error{Code: "invalid", Detail: "memory session identity is invalid"}
	}
	conversation, err := s.lookup(sessionID)
	if err != nil {
		return err
	}
	conversation.mu.Lock()
	internal := systemWorker(conversation.meta)
	conversation.mu.Unlock()
	if internal {
		return &Error{Code: "invalid", Detail: "internal worker sessions do not own memory"}
	}
	return nil
}

func cloneMemoryOperation(view MemoryOperationView) MemoryOperationView {
	if view.Jobs == nil {
		view.Jobs = []WorkerView{}
	} else {
		view.Jobs = append([]WorkerView(nil), view.Jobs...)
	}
	for index := range view.Jobs {
		view.Jobs[index] = cloneWorkerView(view.Jobs[index])
	}
	if view.Commit != nil {
		commit := *view.Commit
		commit.Notes = append([]MemoryNoteRevision(nil), commit.Notes...)
		view.Commit = &commit
	}
	view.Recall = cloneMemoryRecall(view.Recall)
	if view.StartedAt != nil {
		value := *view.StartedAt
		view.StartedAt = &value
	}
	if view.FinishedAt != nil {
		value := *view.FinishedAt
		view.FinishedAt = &value
	}
	if view.Base.Dialog != nil {
		dialog := *view.Base.Dialog
		view.Base.Dialog = &dialog
	}
	return view
}

func memoryOperationTerminal(state string) bool {
	switch state {
	case "completed", "need_more_data", "conflict", "cancelled", "interrupted", "failed":
		return true
	default:
		return false
	}
}

func (r *memoryRuntime) initializeLocked() error {
	if r.initialized {
		return nil
	}
	store, err := r.newOwnerStore(MainAgentOwner())
	if err != nil {
		return err
	}
	r.store = store
	control, err := r.disk.loadControl()
	if err != nil {
		return err
	}
	records, err := r.disk.scanOperations()
	if err != nil {
		return err
	}
	operations := make(map[string]memoryOperationRecord, len(records))
	done := make(map[string]chan struct{}, len(records))
	requestKeys := make(map[string]string, len(records))
	now := time.Now().UTC()
	for _, record := range records {
		if r.sessionDeleted != nil && r.sessionDeleted(record.View.SessionID) {
			continue
		}
		if _, exists := operations[record.View.ID]; exists {
			return fmt.Errorf("duplicated memory operation identity")
		}
		requestKey := memoryOperationRequestKey(record.View)
		if previous := requestKeys[requestKey]; previous != "" && previous != record.View.ID {
			return fmt.Errorf("duplicated memory operation request identity")
		}
		requestKeys[requestKey] = record.View.ID
		if !memoryOperationTerminal(record.View.State) {
			if record.View.State == "committing" && record.Prepared != nil {
				ownedStore, resolveErr := r.storeForSessionLocked(record.View.SessionID)
				if resolveErr != nil {
					return resolveErr
				}
				receipt, found, resolveErr := ownedStore.ResolveCommit(record.Prepared.Commit)
				if resolveErr != nil {
					return resolveErr
				}
				if found {
					record.View.State, record.View.Commit, record.View.Recall, record.View.FinishedAt = "completed", &receipt, cloneMemoryRecall(record.Prepared.Recall), &now
				} else {
					record.View.State, record.View.Error, record.View.FinishedAt = "interrupted", "memory commit has no published receipt after process restart; no provider call or commit was replayed", &now
				}
			} else {
				record.View.State, record.View.Error, record.View.FinishedAt = "interrupted", "memory operation was not terminal before process restart; no provider call or commit was replayed", &now
			}
			if err := r.disk.saveOperation(record); err != nil {
				return err
			}
		}
		operations[record.View.ID] = record
		channel := make(chan struct{})
		if memoryOperationTerminal(record.View.State) {
			close(channel)
		}
		done[record.View.ID] = channel
	}
	r.retainOperations(operations, done, now)
	r.store, r.epoch, r.operations, r.done = store, control.Epoch, operations, done
	r.initialized = true
	return nil
}

func memoryOperationForgettable(record memoryOperationRecord, now time.Time) bool {
	view := record.View
	return memoryOperationTerminal(view.State) && view.Durable && record.Submission == nil && view.Trigger != memoryOperationSubmission &&
		(view.Commit == nil || len(view.Commit.Notes) == 0) && view.FinishedAt != nil && now.Sub(*view.FinishedAt) > memoryOperationRetentionAge
}

// retainOperations forgets old operation receipts that nothing needs any more
// (memoryOperationForgettable) and that are not among their session's newest,
// in the order the status list uses. Admitting a forgotten request again
// repeats nothing: explicit and recall operations need their active owner
// step, and automatic records resume at the durable cursor. A record whose
// file cannot be removed stays, so its request identity stays reserved.
func (r *memoryRuntime) retainOperations(operations map[string]memoryOperationRecord, done map[string]chan struct{}, now time.Time) {
	r.operationsRetainedAt = now
	bySession := map[string][]memoryOperationRecord{}
	for _, record := range operations {
		bySession[record.View.SessionID] = append(bySession[record.View.SessionID], record)
	}
	for _, records := range bySession {
		if len(records) <= memoryOperationsKeptPerSession {
			continue
		}
		sort.Slice(records, func(i, j int) bool {
			if records[i].View.CreatedAt.Equal(records[j].View.CreatedAt) {
				return records[i].View.ID > records[j].View.ID
			}
			return records[i].View.CreatedAt.After(records[j].View.CreatedAt)
		})
		for _, record := range records[memoryOperationsKeptPerSession:] {
			if !memoryOperationForgettable(record, now) || r.disk.deleteOperation(record.View.ID) != nil {
				continue
			}
			delete(operations, record.View.ID)
			delete(done, record.View.ID)
		}
	}
}

// Call under r.mu.
func (r *memoryRuntime) retainOperationsIfDueLocked(now time.Time) {
	if r.initialized && now.Sub(r.operationsRetainedAt) >= memoryOperationRetentionEvery {
		r.retainOperations(r.operations, r.done, now)
	}
}

// pinsLocked names the store receipts that operations which are unfinished,
// or finished without a durably saved result, still need: the prepared commit
// that ResolveCommit looks up after a restart, and the generations their base
// snapshot and refs were read from. Call under r.mu.
func (r *memoryRuntime) pinsLocked() memoryCommitPins {
	pins := memoryCommitPins{keys: map[string]bool{}, generations: map[string]bool{}}
	pinRef := func(value string) {
		if ref, err := decodeMemoryNoteRef(value); err == nil {
			pins.generations[ref.Generation] = true
		}
	}
	for _, record := range r.operations {
		if memoryOperationTerminal(record.View.State) && record.View.Durable {
			continue
		}
		if record.View.Base.Generation != "" {
			pins.generations[record.View.Base.Generation] = true
		}
		if len(record.Selection) > 0 {
			pinRef(record.Selection[0].Source.Ref) // every binding comes from one tree snapshot
		}
		prepared := record.Prepared
		if prepared == nil {
			continue
		}
		pins.keys[memoryRequestKey(prepared.Commit.DialogID, prepared.Commit.RequestID)] = true
		for _, note := range prepared.Commit.Notes {
			if note.Patch != nil {
				pinRef(note.Patch.Evidence.Ref)
			}
		}
		for _, window := range prepared.UnchangedNotes {
			pinRef(window.Source.Ref)
		}
		if prepared.Recall != nil {
			for _, source := range prepared.Recall.Sources {
				pinRef(source.Source.Ref)
			}
		}
	}
	return pins
}

func (r *memoryRuntime) advanceEpochLocked() error {
	control, err := r.disk.loadControl()
	if err != nil {
		return err
	}
	latest := r.epoch
	if control.Epoch > latest {
		latest = control.Epoch
	}
	next := latest + 1
	if next == 0 {
		return fmt.Errorf("memory enable epoch is exhausted")
	}
	if err := r.disk.saveControl(memoryControlRecord{Schema: memoryControlSchema, Epoch: next, UpdatedAt: time.Now().UTC()}); err != nil {
		return err
	}
	r.epoch = next
	return nil
}

func (r *memoryRuntime) interruptLocked(cause string, automaticRecallOnly bool) error {
	now := time.Now().UTC()
	for id, record := range r.operations {
		if memoryOperationTerminal(record.View.State) || automaticRecallOnly &&
			(record.View.Kind != "recall" || record.View.Trigger == memoryOperationExplicit) {
			continue
		}
		if record.View.State == "committing" && record.Prepared != nil {
			store, resolveErr := r.storeForSessionLocked(record.View.SessionID)
			if resolveErr != nil {
				return resolveErr
			}
			receipt, found, resolveErr := store.ResolveCommit(record.Prepared.Commit)
			if resolveErr != nil {
				return resolveErr
			}
			if found {
				record.View.State, record.View.Commit, record.View.Recall, record.View.FinishedAt = "completed", &receipt, cloneMemoryRecall(record.Prepared.Recall), &now
			} else {
				record.View.State, record.View.Error, record.View.FinishedAt = "cancelled", cause, &now
			}
		} else {
			record.View.State, record.View.Error, record.View.FinishedAt = "cancelled", cause, &now
		}
		if err := r.disk.saveOperation(record); err != nil {
			return err
		}
		r.operations[id] = record
		r.signalLocked(id)
	}
	return nil
}

func (r *memoryRuntime) signalLocked(id string) {
	channel := r.done[id]
	if channel == nil {
		channel = make(chan struct{})
		r.done[id] = channel
	}
	select {
	case <-channel:
	default:
		close(channel)
	}
}

func (r *memoryRuntime) reconcilePreferenceLocked() (bool, error) {
	if r.preference == nil {
		return false, nil
	}
	enabled, err := r.preference.SmartMemoryEnabled()
	if err != nil {
		return false, err
	}
	if enabled == r.enabled {
		if r.initialized {
			control, controlErr := r.disk.loadControl()
			if controlErr != nil {
				return false, controlErr
			}
			if control.Epoch < r.epoch {
				return false, fmt.Errorf("memory durable epoch moved backwards")
			}
			if control.Epoch > r.epoch {
				r.epoch = control.Epoch
			}
		}
		return enabled, nil
	}
	if enabled {
		if err := r.initializeLocked(); err != nil {
			return false, err
		}
		if err := r.advanceEpochLocked(); err != nil {
			return false, err
		}
		r.enabled = true
		return true, nil
	}
	if r.initialized {
		if err := r.advanceEpochLocked(); err != nil {
			return false, err
		}
		if err := r.interruptLocked("memory was disabled", false); err != nil {
			return false, err
		}
	}
	r.stopRegroupLocked("memory was disabled")
	r.enabled = false
	return false, nil
}

func (r *memoryRuntime) viewsLocked(sessionID string, limit int) []MemoryOperationView {
	views := make([]MemoryOperationView, 0)
	for _, record := range r.operations {
		if record.View.SessionID == sessionID {
			views = append(views, cloneMemoryOperation(record.View))
		}
	}
	sort.Slice(views, func(i, j int) bool {
		if views[i].CreatedAt.Equal(views[j].CreatedAt) {
			return views[i].ID > views[j].ID
		}
		return views[i].CreatedAt.After(views[j].CreatedAt)
	})
	if len(views) > limit {
		views = views[:limit]
	}
	return views
}

func (s *Service) memoryStatusLocked(ctx context.Context, sessionID string) (MemoryStatus, error) {
	if err := ctx.Err(); err != nil {
		return MemoryStatus{}, err
	}
	if s.memory == nil || s.memory.preference == nil {
		return MemoryStatus{SessionID: sessionID, Operations: []MemoryOperationView{}}, nil
	}
	enabled, err := s.memory.reconcilePreferenceLocked()
	if err != nil {
		return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
	}
	autosearch, err := s.memory.preference.SmartMemoryAutosearch()
	if err != nil {
		return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
	}
	status := MemoryStatus{Enabled: enabled, Autosearch: autosearch, SessionID: sessionID, Operations: []MemoryOperationView{}}
	if preference, ok := s.memory.preference.(SelfImprovementPreference); ok {
		value, err := preference.SelfImprovement()
		if err != nil {
			return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
		}
		value = value && enabled
		status.SelfImprovement = &value
	}
	if !enabled {
		return status, nil
	}
	status.Epoch = s.memory.epoch
	if sessionID == "" {
		return status, nil
	}
	store, err := s.memory.storeForSessionLocked(sessionID)
	if err != nil {
		return MemoryStatus{}, err
	}
	s.kickMemoryRegroupLocked()
	snapshot, regroups, err := store.statusSnapshot(sessionID)
	if err != nil {
		return MemoryStatus{}, err
	}
	status.Store, status.Operations = &snapshot, s.memory.viewsLocked(sessionID, 16)
	status.Regroup = s.memory.regroupStatusLocked(store, regroups)
	if status.SelfImprovement != nil {
		status.SelfImprovementStatus = lessonBookForRoot(store.root).status(*status.SelfImprovement)
	}
	provider := ""
	if snapshot.Dialog != nil {
		provider = snapshot.Dialog.Route.Provider
	}
	status.Error = memoryProviderError(provider)
	return status, nil
}

func (s *Service) MemoryStatus(ctx context.Context, sessionID string) (MemoryStatus, error) {
	if err := s.validateMemoryOwner(sessionID, true); err != nil {
		return MemoryStatus{}, err
	}
	s.ensureMemoryWorkerRecovery(sessionID)
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return MemoryStatus{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	s.memory.mu.Lock()
	status, err := s.memoryStatusLocked(ctx, sessionID)
	s.memory.mu.Unlock()
	if err != nil {
		return MemoryStatus{}, err
	}
	for index := range status.Operations {
		status.Operations[index] = s.projectMemoryOperationJobs(status.Operations[index])
	}
	return status, nil
}

func (s *Service) SetMemoryEnabled(ctx context.Context, sessionID string, enabled bool) (MemoryStatus, error) {
	if err := ctx.Err(); err != nil {
		return MemoryStatus{}, err
	}
	if err := s.validateMemoryOwner(sessionID, true); err != nil {
		return MemoryStatus{}, err
	}
	if s.memory == nil || s.memory.preference == nil {
		return MemoryStatus{}, &Error{Code: "unavailable", Detail: "memory preference authority is unavailable"}
	}
	var workerEvents []WorkerView
	s.admissions.RLock()
	defer func() {
		s.admissions.RUnlock()
		for _, event := range workerEvents {
			s.publishWorker(event)
		}
	}()
	if s.isClosed() {
		return MemoryStatus{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	var cancelled []MemoryOperationView
	s.memory.mu.Lock()
	defer func() {
		s.memory.mu.Unlock()
		workerEvents = s.stopCancelledMemoryWorkers(cancelled, "memory_disabled")
	}()
	if err := ctx.Err(); err != nil {
		return MemoryStatus{}, err
	}
	current, err := s.memory.preference.SmartMemoryEnabled()
	if err != nil {
		return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if current != enabled {
		if enabled {
			if err := s.memory.initializeLocked(); err != nil {
				return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
			}
			if err := s.memory.advanceEpochLocked(); err != nil {
				return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
			}
			if err := s.memory.preference.SetSmartMemoryEnabled(true); err != nil {
				return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
			}
			s.memory.enabled = true
		} else {
			if err := s.memory.preference.SetSmartMemoryEnabled(false); err != nil {
				return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
			}
			if s.memory.initialized {
				for _, record := range s.memory.operations {
					if !memoryOperationTerminal(record.View.State) {
						cancelled = append(cancelled, record.View)
					}
				}
				if err := s.memory.advanceEpochLocked(); err != nil {
					s.memory.enabled = false
					return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
				}
				if err := s.memory.interruptLocked("memory was disabled", false); err != nil {
					s.memory.enabled = false
					return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
				}
			}
			s.memory.stopRegroupLocked("memory was disabled")
			s.memory.enabled = false
		}
	} else if _, err := s.memory.reconcilePreferenceLocked(); err != nil {
		return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
	}
	return s.memoryStatusLocked(ctx, sessionID)
}

func (s *Service) SetMemoryAutosearch(ctx context.Context, sessionID string, enabled bool) (MemoryStatus, error) {
	if err := ctx.Err(); err != nil {
		return MemoryStatus{}, err
	}
	if err := s.validateMemoryOwner(sessionID, true); err != nil {
		return MemoryStatus{}, err
	}
	if s.memory == nil || s.memory.preference == nil {
		return MemoryStatus{}, &Error{Code: "unavailable", Detail: "memory preference authority is unavailable"}
	}
	var workerEvents []WorkerView
	s.admissions.RLock()
	defer func() {
		s.admissions.RUnlock()
		for _, event := range workerEvents {
			s.publishWorker(event)
		}
	}()
	if s.isClosed() {
		return MemoryStatus{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	var cancelled []MemoryOperationView
	s.memory.mu.Lock()
	defer func() {
		s.memory.mu.Unlock()
		workerEvents = s.stopCancelledMemoryRecallWorkers(cancelled)
	}()
	if err := s.memory.preference.SetSmartMemoryAutosearch(enabled); err != nil {
		return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if !enabled && s.memory.initialized {
		// Finish admitted lookups now, even if their provider has not replied.
		// Turning autosearch on again cannot revive those stale operations.
		for _, record := range s.memory.operations {
			if record.View.Kind == "recall" && record.View.Trigger != memoryOperationExplicit && !memoryOperationTerminal(record.View.State) {
				cancelled = append(cancelled, record.View)
			}
		}
		if err := s.memory.interruptLocked("memory autosearch was disabled", true); err != nil {
			return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
		}
	}
	return s.memoryStatusLocked(ctx, sessionID)
}

func (s *Service) stopCancelledMemoryRecallWorkers(operations []MemoryOperationView) []WorkerView {
	return s.stopCancelledMemoryWorkers(operations, "memory_autosearch_disabled")
}

func (s *Service) stopCancelledMemoryWorkers(operations []MemoryOperationView, cause string) []WorkerView {
	var events []WorkerView
	for _, operation := range operations {
		scope := s.memoryOperationScope(operation)
		parent, err := s.lookup(scope.SessionID)
		if err != nil {
			continue
		}
		// A worker may have passed its guard before the operation was cancelled
		// but not yet appeared in View.Jobs. Parent writes serialize that window
		// with this exact request lookup, and with queued child admission.
		parent.writes.Lock()
		events = append(events, s.stopWorkerRequestsOwnedLocked(scope.SessionID, scope.TurnID, memoryWorkerRequestIDs(operation.ID), cause)...)
		parent.writes.Unlock()
	}
	return events
}

func validMemoryRoute(provider, model string) bool {
	if !utf8.ValidString(provider) || !utf8.ValidString(model) || len(provider) > 256 || len(model) > 256 {
		return false
	}
	kind, route, ok := strings.Cut(strings.TrimSpace(provider), ":")
	return ok && strings.TrimSpace(route) != "" && (kind == "api" || kind == "builtin" || kind == "local" || kind == "cli")
}

func (s *Service) SetMemoryRoute(ctx context.Context, sessionID, provider, model string) (MemoryStatus, error) {
	if err := ctx.Err(); err != nil {
		return MemoryStatus{}, err
	}
	provider, model = strings.TrimSpace(provider), strings.TrimSpace(model)
	if !validMemoryRoute(provider, model) {
		return MemoryStatus{}, &Error{Code: "invalid", Detail: "memory route requires an api, builtin, local or cli provider"}
	}
	if err := s.validateMemoryOwner(sessionID, false); err != nil {
		return MemoryStatus{}, err
	}
	owner, err := s.lookup(sessionID)
	if err != nil {
		return MemoryStatus{}, err
	}
	s.ensureConversationRecovery(sessionID)
	s.load(owner)
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return MemoryStatus{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	owner.writes.Lock()
	defer owner.writes.Unlock()
	owner.mu.Lock()
	selectedTurnID := ""
	if owner.active != nil {
		selectedTurnID = owner.active.id
	}
	owner.mu.Unlock()
	s.memory.mu.Lock()
	defer s.memory.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return MemoryStatus{}, err
	}
	enabled, err := s.memory.reconcilePreferenceLocked()
	if err != nil {
		return MemoryStatus{}, &Error{Code: "storage", Detail: err.Error()}
	}
	if !enabled {
		return s.memoryStatusLocked(ctx, sessionID)
	}
	store, err := s.memory.storeForSessionLocked(sessionID)
	if err != nil {
		return MemoryStatus{}, err
	}
	snapshot, err := store.Snapshot(sessionID)
	if err != nil {
		return MemoryStatus{}, err
	}
	if snapshot.Dialog != nil && snapshot.Dialog.Route.Provider == provider && snapshot.Dialog.Route.Model == model &&
		snapshot.Dialog.Route.TurnID == selectedTurnID &&
		(snapshot.Dialog.Route.Source == "selected" || selectedTurnID != "" && snapshot.Dialog.Route.Source == "turn") {
		// Opening/presenting the conversation echoes the selected route from the
		// UI. A matching route already bound to this active turn is an
		// acknowledgement, not a mutation: changing only its source/revisions
		// would invalidate an in-flight automatic recall. An idle selection still
		// binds to the next turn, and actual provider/model changes still fence.
		return s.memoryStatusLocked(ctx, sessionID)
	}
	dialogRevision, routeRevision := uint64(0), uint64(0)
	if snapshot.Dialog != nil {
		dialogRevision, routeRevision = snapshot.Dialog.Revision, snapshot.Dialog.Route.Revision
	}
	identity := fmt.Sprintf("%s\n%s\n%s\n%d\n%d", sessionID, provider, model, dialogRevision, routeRevision)
	hash := memoryHash([]byte(identity))
	_, err = store.commitRetaining(MemoryCommitRequest{RequestID: "memory-route-" + hash[:24], InputSHA256: hash, ExpectedGlobalRevision: snapshot.GlobalRevision,
		DialogID: sessionID, ExpectedDialogRevision: dialogRevision, Route: &MemoryRouteUpdate{ExpectedRevision: routeRevision, Provider: provider, Model: model,
			Source: "selected", TurnID: selectedTurnID}}, s.memory.pinsLocked())
	if err != nil {
		return MemoryStatus{}, err
	}
	return s.memoryStatusLocked(ctx, sessionID)
}

func (r *memoryRuntime) close() {
	r.mu.Lock()
	r.closed = true
	r.stopRegroupLocked("conversation service closed")
	if r.initialized {
		_ = r.interruptLocked("conversation service closed", false)
	}
	stores := make([]*MemoryStore, 0, len(r.ownerStores)+1)
	if r.store != nil {
		stores = append(stores, r.store)
	}
	for _, store := range r.ownerStores {
		stores = append(stores, store)
	}
	regroup := r.regroup.idle
	r.mu.Unlock()
	deadline := time.Now().Add(memoryJanitorCloseWait)
	if regroup != nil {
		select { // a cancelled regroup publishes nothing; let it unwind
		case <-regroup:
		case <-time.After(time.Until(deadline)):
		}
	}
	for _, store := range stores {
		store.waitJanitor(time.Until(deadline))
	}
}
