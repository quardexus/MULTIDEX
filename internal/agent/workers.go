// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent/subagents"
	"github.com/quardexus/multidex/internal/inference"
)

// Both limits belong to one lane.
const (
	maxRunningWorkers = 2
	maxQueuedWorkers  = 8
)

// workerLane is the group of jobs that wait for each other: the subagents of
// one level under a conversation, or the jobs of the host for it. A waiting
// parent keeps its slot, so its children need slots of their own level.
type workerLane struct {
	conversation string
	depth        int // 0 for jobs of the host: they start no others
}

func (s *Service) workerLane(parentID string, depth int, request WorkerRequest) workerLane {
	if serviceWorkerRequest(request) {
		depth = 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for range maxSubagentDepth + 1 { // from a subagent up to the conversation of the user
		conv := s.sessions[parentID]
		if conv == nil || conv.meta.Internal == nil {
			break
		}
		parentID = conv.meta.Internal.ParentSessionID
	}
	return workerLane{parentID, depth}
}

type workerEntry struct {
	record        workerRecord
	done          chan struct{}
	once          sync.Once
	running       bool
	needsRecovery bool
	// This process created the job's active marker and has not removed it.
	marked bool
}

type workerRuntime struct {
	mu         sync.Mutex
	recoveryMu sync.Mutex
	jobs       map[string]*workerEntry
	byRequest  map[string]string
	// Damaged journals cannot safely admit requests whose original identity
	// may be unreadable. Valid recovered jobs remain observable.
	recoveryBlocked     map[string]bool
	recoveryUnavailable bool
	// Owner journals listed at startup whose records have not been read yet.
	unread map[string]workerJournal
	// Job identity -> number of non-deleted owners whose journal holds it, and
	// the identities of each owner, released when that owner is deleted.
	identities map[string]int
	owned      map[string][]string
	// Identities rejected by a load or proof; later loads still see them.
	invalid map[string]bool
	queue   []string
	running int
	closed  bool
}

func newWorkerRuntime() workerRuntime {
	return workerRuntime{jobs: map[string]*workerEntry{}, byRequest: map[string]string{}, recoveryBlocked: map[string]bool{},
		unread: map[string]workerJournal{}, identities: map[string]int{}, owned: map[string][]string{}, invalid: map[string]bool{}}
}

func workerRequestKey(parentSessionID, parentTurnID, requestID string) string {
	return parentSessionID + "\n" + parentTurnID + "\n" + requestID
}

func canonicalWorkerPacket(request WorkerRequest) ([]byte, string, error) {
	policy, system := workerVersions(request)
	envelope := struct {
		Policy  string        `json:"policy"`
		System  string        `json:"system"`
		Request WorkerRequest `json:"request"`
	}{policy, system, request}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), nil
}

func workerCallerPacketHash(request WorkerRequest) (string, error) {
	caller := request
	caller.Material = make([]WorkerMaterial, 0, len(request.Material))
	for _, material := range request.Material {
		if material.Memory == nil {
			caller.Material = append(caller.Material, material)
		}
	}
	_, hash, err := canonicalWorkerPacket(caller)
	return hash, err
}

func workerRecordIdentity(record workerRecord) string {
	if record.CallerSHA256 != "" {
		return record.CallerSHA256
	}
	return record.View.PacketSHA256
}

func cloneWorkerView(view WorkerView) WorkerView {
	if view.Live != nil {
		live := *view.Live
		view.Live = &live
	}
	if view.StartedAt != nil {
		started := *view.StartedAt
		view.StartedAt = &started
	}
	if view.FinishedAt != nil {
		finished := *view.FinishedAt
		view.FinishedAt = &finished
	}
	if view.Result.Usage != nil {
		usage := *view.Result.Usage
		cloneCount := func(source *int64) *int64 {
			if source == nil {
				return nil
			}
			value := *source
			return &value
		}
		usage.InputTokens, usage.OutputTokens = cloneCount(usage.InputTokens), cloneCount(usage.OutputTokens)
		usage.CacheReadTokens, usage.CacheWriteTokens = cloneCount(usage.CacheReadTokens), cloneCount(usage.CacheWriteTokens)
		usage.UncachedInputTokens = cloneCount(usage.UncachedInputTokens)
		usage.PrefillDurationNS, usage.DecodeDurationNS = cloneCount(usage.PrefillDurationNS), cloneCount(usage.DecodeDurationNS)
		view.Result.Usage = &usage
	}
	view.Result.Capacity = view.Result.Capacity.Clone()
	if view.Result.ElapsedMS != nil {
		elapsed := *view.Result.ElapsedMS
		view.Result.ElapsedMS = &elapsed
	}
	if view.Result.Ref != nil {
		ref := *view.Result.Ref
		view.Result.Ref = &ref
	}
	return view
}

func workerTerminal(state string) bool {
	return state == "completed" || state == "incomplete" || state == "failed" || state == "interrupted"
}

func (entry *workerEntry) finish() { entry.once.Do(func() { close(entry.done) }) }

func (s *Service) saveWorkerLocked(entry *workerEntry) error {
	entry.record.View.Durable = true
	if err := s.store.saveWorkerRecord(entry.record, entry.marked); err != nil {
		entry.record.View.Durable = false
		return err
	}
	entry.marked = !workerTerminal(entry.record.View.State)
	return nil
}

// saveWorkerOrLogLocked is for a save that the job's next save or a restart makes up for.
func (s *Service) saveWorkerOrLogLocked(entry *workerEntry) {
	if err := s.saveWorkerLocked(entry); err != nil {
		view := entry.record.View
		log.Printf("Worker job %q in session %q was not saved as %s: %v", view.ID, view.ParentSessionID, view.State, err)
	}
}

func (s *Service) validateWorkerMaterials(parentID string, turn Turn, request WorkerRequest) error {
	for _, material := range request.Material {
		source := material.Provenance
		if source == nil {
			continue
		}
		if strings.HasPrefix(source.Source.Ref, "active-user:") {
			expected := activeUserMemoryWindow(turn, source.Scope)
			if source.Source.Ref != expected.Source.Ref || source.Source.Kind != "turn_user" || source.Source.TurnID != turn.ID || source.Source.TurnNumber != turn.Number ||
				source.Source.TurnRevision == 0 || source.Source.TurnRevision > turn.Revision || source.Source.Field != "text" || !source.Source.Sealed || source.Source.Completeness != "exact" ||
				source.Offset < 0 || source.NextOffset < source.Offset || source.Total != expected.Total ||
				source.NextOffset-source.Offset != int64(utf8.RuneCountInString(material.Text)) {
				return &Error{Code: "invalid", Detail: "worker active-user material differs from its durable owner"}
			}
			text, total, textErr := directHistoryWindow(turn.Text, source.Offset, int(source.NextOffset-source.Offset))
			if textErr != nil || total != source.Total || text != material.Text {
				return &Error{Code: "invalid", Detail: "worker active-user material text differs from its durable owner"}
			}
			continue
		}
		historicalMemory := request.Purpose == memoryRecordPurpose && source.Scope.ThroughTurn == turn.Number
		if !historicalMemory && (turn.Context == nil || source.Scope != turn.Context.Scope) {
			return &Error{Code: "invalid", Detail: "worker material scope differs from the parent's pinned history"}
		}
		limit := source.NextOffset - source.Offset
		window, err := s.ReadHistory(parentID, source.Scope, source.Source.Ref, source.Offset, int(limit))
		if err != nil || window.Text != material.Text || window.Offset != source.Offset || window.NextOffset != source.NextOffset ||
			window.Total != source.Total || !reflect.DeepEqual(window.Source, source.Source) {
			return &Error{Code: "invalid", Detail: "worker material differs from its parent-owned history window"}
		}
	}
	return nil
}

func (s *Service) StartJob(ctx context.Context, scope CallScope, request WorkerRequest) (WorkerView, error) {
	var resolveErr error
	request, resolveErr = s.resolveSubagentRequest(scope, request)
	if resolveErr != nil {
		return WorkerView{}, resolveErr
	}
	if request.Purpose != "" || request.OutputSchema != "" || request.OutputSourceRefs != nil || request.OutputSelectedSourceRef != "" {
		return WorkerView{}, &Error{Code: "invalid", Detail: "worker purpose and output schema are host-owned"}
	}
	for _, material := range request.Material {
		if material.Memory != nil {
			return WorkerView{}, &Error{Code: "invalid", Detail: "worker memory evidence is host-owned"}
		}
	}
	normalized, err := validateWorkerRequest(request)
	if err != nil {
		return WorkerView{}, err
	}
	_, callerHash, err := canonicalWorkerPacket(normalized)
	if err != nil {
		return WorkerView{}, err
	}
	if !hasWorkerTools(scope.Mode) || !sessionName.MatchString(scope.SessionID) || scope.TurnID == "" || !legacyIDPattern.MatchString(scope.StepID) {
		return WorkerView{}, &Error{Code: "invalid", Detail: "worker ownership scope is invalid"}
	}
	key := workerRequestKey(scope.SessionID, scope.TurnID, normalized.RequestID)
	s.ensureConversationRecovery(scope.SessionID)
	s.workers.mu.Lock()
	if existingID := s.workers.byRequest[key]; existingID != "" {
		entry := s.workers.jobs[existingID]
		view := cloneWorkerView(entry.record.View)
		identity := workerRecordIdentity(entry.record)
		s.workers.mu.Unlock()
		if identity != callerHash {
			return WorkerView{}, &Error{Code: "conflict", Detail: "worker request_id already belongs to a different packet or route"}
		}
		view.Replayed = true
		return view, nil
	}
	s.workers.mu.Unlock()
	// A child gets only the material its caller chose; memory is not added.
	return s.startJob(ctx, scope, normalized, workerStartOptions{})
}

func (s *Service) workerStructuredOutput(conv *conversation) (*inference.StructuredOutput, error) {
	conv.mu.Lock()
	childID := conv.meta.ID
	var internal InternalSession
	if conv.meta.Internal != nil {
		internal = *conv.meta.Internal
	}
	conv.mu.Unlock()
	if internal.Kind != "worker" {
		return nil, nil
	}
	s.ensureWorkerLedgers(internal.ParentSessionID)
	s.workers.mu.Lock()
	entry := s.workers.jobs[internal.JobID]
	if entry == nil || entry.needsRecovery || entry.record.View.Child.SessionID != childID || entry.record.View.Child.RequestID != internal.RequestID ||
		entry.record.View.ParentSessionID != internal.ParentSessionID || entry.record.View.ParentTurnID != internal.ParentTurnID || entry.record.View.ParentStepID != internal.ParentStepID {
		s.workers.mu.Unlock()
		return nil, &Error{Code: "storage", Detail: "worker output schema ownership differs from durable job"}
	}
	contract := entry.record.Request.OutputSchema
	selectedSourceRef := entry.record.Request.OutputSelectedSourceRef
	var sourceRefs []string
	if entry.record.Request.OutputSourceRefs != nil {
		sourceRefs = append([]string{}, entry.record.Request.OutputSourceRefs...)
	}
	s.workers.mu.Unlock()
	if contract == "" {
		return nil, nil
	}
	output, err := inference.StructuredOutputForContract(contract)
	if sourceRefs != nil || selectedSourceRef != "" {
		output, err = inference.StructuredOutputForSelectedSourceRef(contract, sourceRefs, selectedSourceRef)
	}
	if err != nil {
		return nil, &Error{Code: "storage", Detail: err.Error()}
	}
	return output, nil
}

func (s *Service) startJobGuarded(ctx context.Context, scope CallScope, request WorkerRequest, guard func(*conversation) error) (WorkerView, error) {
	if (request.Purpose != contextOptimizationPurpose && request.Purpose != memoryRecordPurpose && request.Purpose != memoryRecallPurpose) || guard == nil {
		return WorkerView{}, &Error{Code: "invalid", Detail: "guarded worker purpose is invalid"}
	}
	return s.startJob(ctx, scope, request, workerStartOptions{guard: guard})
}

type workerStartOptions struct {
	guard               func(*conversation) error
	callerSHA256        string
	allowTerminalParent bool
}

// A private guarded memory job can execute for an ordinary session without
// granting workers.start, context.optimize, build or edit tools to its model.
func ordinaryMemoryWorker(mode, purpose string) bool {
	return mode == toolsMode && (purpose == memoryRecordPurpose || purpose == memoryRecallPurpose)
}

func guardedWorkerMode(mode string, request WorkerRequest, options workerStartOptions) bool {
	return hasWorkerTools(mode) || options.guard != nil && ordinaryMemoryWorker(mode, request.Purpose)
}

func (s *Service) startHistoricalJobGuarded(ctx context.Context, scope CallScope, request WorkerRequest, callerSHA256 string, guard func(*conversation) error) (WorkerView, error) {
	if request.Purpose != memoryRecordPurpose || guard == nil || callerSHA256 != "" {
		return WorkerView{}, &Error{Code: "invalid", Detail: "historical worker purpose is invalid"}
	}
	return s.startJob(ctx, scope, request, workerStartOptions{guard: guard, allowTerminalParent: true})
}

func (s *Service) startJob(ctx context.Context, scope CallScope, request WorkerRequest, options workerStartOptions) (WorkerView, error) {
	if err := ctx.Err(); err != nil {
		return WorkerView{}, err
	}
	normalized, err := validateWorkerRequest(request)
	if err != nil {
		return WorkerView{}, err
	}
	if !guardedWorkerMode(scope.Mode, request, options) || !sessionName.MatchString(scope.SessionID) || scope.TurnID == "" || !legacyIDPattern.MatchString(scope.StepID) {
		return WorkerView{}, &Error{Code: "invalid", Detail: "worker ownership scope is invalid"}
	}
	packet, hash, err := canonicalWorkerPacket(normalized)
	if err != nil {
		return WorkerView{}, &Error{Code: "invalid", Detail: err.Error()}
	}
	if len(packet) > maxWorkerPacketBytes {
		return WorkerView{}, &Error{Code: "invalid", Detail: "versioned worker packet exceeds 64 KiB"}
	}
	parent, err := s.lookup(scope.SessionID)
	if err != nil {
		return WorkerView{}, err
	}
	s.ensureConversationRecovery(scope.SessionID)
	s.load(parent)
	parent.mu.Lock()
	var owner Turn
	for _, turn := range parent.turns {
		if turn.ID == scope.TurnID {
			owner = turn
			break
		}
	}
	ownerDurableRevision := parent.durable
	historicalOwner := canOwnWorker(parent.meta) && guardedWorkerMode(parent.meta.Mode, request, options) && owner.ID != ""
	// An active turn exists only after its acceptance record was committed.
	// Streaming callbacks may advance its live revision ahead of durable without
	// invalidating that immutable ownership fact.
	validOwner := historicalOwner && ownerDurableRevision > 0 && parent.storageError == ""
	if options.allowTerminalParent {
		validOwner = validOwner && owner.State == "completed" && owner.Revision > 0 && owner.Revision <= ownerDurableRevision
	} else {
		validOwner = validOwner && parent.active != nil && parent.active.id == scope.TurnID && !parent.live.Stopping && parent.active.cause == ""
	}
	unreadable := owner.ID == "" && parent.storageError != ""
	parent.mu.Unlock()
	if unreadable {
		return WorkerView{}, &Error{Code: "storage", Detail: "the saved history of this conversation cannot be read"}
	}
	if !historicalOwner {
		return WorkerView{}, &Error{Code: "invalid", Detail: "worker owner must be a worker-capable turn"}
	}
	key := workerRequestKey(scope.SessionID, scope.TurnID, normalized.RequestID)
	s.workers.mu.Lock()
	if existingID := s.workers.byRequest[key]; existingID != "" {
		entry := s.workers.jobs[existingID]
		view := cloneWorkerView(entry.record.View)
		s.workers.mu.Unlock()
		identity := hash
		if options.callerSHA256 != "" {
			identity = options.callerSHA256
		}
		if workerRecordIdentity(entry.record) != identity {
			return WorkerView{}, &Error{Code: "conflict", Detail: "worker request_id already belongs to a different packet or route"}
		}
		view.Replayed = true
		return view, nil
	}
	if err := s.workerRecoveryAdmissionErrorLocked(scope.SessionID, owner.AcceptedAt); err != nil {
		s.workers.mu.Unlock()
		return WorkerView{}, err
	}
	s.workers.mu.Unlock()
	if !validOwner {
		return WorkerView{}, &Error{Code: "invalid", Detail: "worker owner must be the exact active durable worker-capable turn"}
	}
	if err := s.validateEffort(ctx, normalized.Provider, normalized.Model, normalized.Effort); err != nil {
		return WorkerView{}, err
	}
	if err := s.validateWorkerMaterials(scope.SessionID, owner, normalized); err != nil {
		return WorkerView{}, err
	}

	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return WorkerView{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if _, err := s.lookup(scope.SessionID); err != nil {
		s.admissions.RUnlock()
		return WorkerView{}, err
	}
	parent.writes.Lock()
	view, fresh, admitErr := func() (WorkerView, bool, error) {
		if err := ctx.Err(); err != nil {
			return WorkerView{}, false, err
		}
		parent.mu.Lock()
		validOwner = canOwnWorker(parent.meta) && guardedWorkerMode(parent.meta.Mode, request, options) && parent.durable >= ownerDurableRevision && parent.storageError == ""
		if options.allowTerminalParent {
			validOwner = validOwner && owner.State == "completed"
		} else {
			validOwner = validOwner && parent.active != nil && parent.active.id == scope.TurnID && !parent.live.Stopping && parent.active.cause == ""
		}
		var guardErr error
		if validOwner && options.guard != nil {
			guardErr = options.guard(parent)
		}
		childMode, childSystem, childFlow, childOwner := parent.meta.Mode, parent.meta.System, cloneFlowPin(parent.meta.Flow), metaAgentOwner(parent.meta)
		depth := 1
		if parent.meta.Internal != nil {
			depth = parent.meta.Internal.Depth + 1
		}
		parent.mu.Unlock()
		if guardErr != nil {
			return WorkerView{}, false, guardErr
		}
		if !validOwner {
			return WorkerView{}, false, &Error{Code: "conflict", Detail: "worker owner is no longer active"}
		}
		s.workers.mu.Lock()
		defer s.workers.mu.Unlock()
		if existingID := s.workers.byRequest[key]; existingID != "" {
			entry := s.workers.jobs[existingID]
			existing := cloneWorkerView(entry.record.View)
			identity := hash
			if options.callerSHA256 != "" {
				identity = options.callerSHA256
			}
			if workerRecordIdentity(entry.record) != identity {
				return WorkerView{}, false, &Error{Code: "conflict", Detail: "worker request_id already belongs to a different packet or route"}
			}
			existing.Replayed = true
			return existing, false, nil
		}
		if err := s.workerRecoveryAdmissionErrorLocked(scope.SessionID, owner.AcceptedAt); err != nil {
			return WorkerView{}, false, err
		}
		if guardedMemoryWorker(normalized, options) {
			// Host-owned memory work is independent of public delegation. Its
			// exact operation guard, packet and isolation policy remain mandatory,
			// including when the parent or worker uses a ready-made CLI agent.
			childMode, childSystem, childFlow = "", workerSystem, nil
		} else if normalized.ToolScope != workerToolScopeAgent {
			definition, buildErr := subagents.Build(executionRoute(owner).Provider, normalized.Provider, normalized.Model, packet)
			if buildErr != nil {
				return WorkerView{}, false, &Error{Code: "invalid", Detail: buildErr.Error()}
			}
			childMode, childSystem, childFlow = "", definition.System, nil
		} else if !ownAgentTurn(owner) || depth > maxSubagentDepth {
			return WorkerView{}, false, &Error{Code: "invalid", Detail: "subagent requires an own-agent parent and depth at most four"}
		}
		waiting, lane := 0, s.workerLane(scope.SessionID, depth, normalized)
		for _, id := range s.workers.queue {
			if other := s.workers.jobs[id]; other != nil && s.workerLane(other.record.View.ParentSessionID, other.record.View.Depth, other.record.Request) == lane {
				waiting++
			}
		}
		if waiting >= maxQueuedWorkers {
			return WorkerView{}, false, &Error{Code: "busy", Detail: "worker queue is full"}
		}
		jobSuffix, jobErr := newID()
		childSuffix, childErr := newID()
		requestSuffix, requestErr := newID()
		if jobErr != nil || childErr != nil || requestErr != nil {
			return WorkerView{}, false, fmt.Errorf("create worker identity")
		}
		now := time.Now().UTC()
		jobID, childID, childRequestID := "job-"+jobSuffix, "chat-"+childSuffix, "worker-"+requestSuffix
		// Unread journals are not in jobs; their identities are in the index.
		if s.workers.jobs[jobID] != nil || s.workers.identities[jobID] > 0 || s.workers.invalid[jobID] {
			return WorkerView{}, false, fmt.Errorf("create worker identity")
		}
		created := WorkerView{ID: jobID, ParentSessionID: scope.SessionID, ParentTurnID: scope.TurnID, ParentStepID: scope.StepID,
			ParentTurnNumber: owner.Number, ParentRevision: ownerDurableRevision, RequestID: normalized.RequestID, PacketSHA256: hash,
			Provider: normalized.Provider, Model: normalized.Model, Effort: normalized.Effort, Depth: depth, Profile: inference.ProfileAgent, ToolScope: normalized.ToolScope, Purpose: normalized.Purpose,
			State: "queued", CreatedAt: now, Child: WorkerChildRef{SessionID: childID, RequestID: childRequestID}}
		policyVersion, systemVersion := workerVersions(normalized)
		entry := &workerEntry{record: workerRecord{Schema: workerJobSchema, PolicyVersion: policyVersion, SystemVersion: systemVersion,
			CallerSHA256: options.callerSHA256, Request: normalized, View: created}, done: make(chan struct{})}
		if normalized.ToolScope == workerToolScopeAgent {
			entry.record.ChildMode, entry.record.ChildSystem, entry.record.ChildFlow = childMode, childSystem, childFlow
		}
		if err := s.saveWorkerLocked(entry); err != nil {
			return WorkerView{}, false, &Error{Code: "storage", Detail: err.Error()}
		}
		s.workers.jobs[jobID], s.workers.byRequest[key] = entry, jobID
		s.workers.identities[jobID]++
		s.workers.owned[scope.SessionID] = append(s.workers.owned[scope.SessionID], jobID)
		internal := &InternalSession{Kind: "worker", JobID: jobID, ParentSessionID: scope.SessionID, ParentTurnID: scope.TurnID, ParentStepID: scope.StepID, RequestID: childRequestID}
		if normalized.ToolScope == workerToolScopeAgent {
			internal.Kind = "subagent"
			internal.Depth = depth
		}
		meta := sessionMeta{Schema: sessionSchema, ID: childID, Mode: childMode, System: childSystem, Flow: childFlow, CreatedAt: now, Internal: internal, Owner: &childOwner}
		if isToolsMode(childMode) {
			meta.Schema = toolsSessionSchema
			meta.RootVersion = rootVersion
		}
		// Memory and optimization workers keep their session in memory unless
		// the debug port is open; the job record above carries their result.
		inMemory := serviceWorkerRequest(normalized) && !s.PersistsServiceSessions()
		if err := s.store.createInternalSession(meta, inMemory); err != nil {
			finished := time.Now().UTC()
			entry.record.View.State, entry.record.View.Cause, entry.record.View.Error = "failed", "storage_error", err.Error()
			entry.record.View.FinishedAt = &finished
			if saveErr := s.saveWorkerLocked(entry); saveErr != nil {
				err = fmt.Errorf("%w; the failed job was not recorded either: %v", err, saveErr)
				entry.record.View.Error = err.Error()
			}
			entry.finish()
			return cloneWorkerView(entry.record.View), false, &Error{Code: "storage", Detail: err.Error()}
		}
		s.mu.Lock()
		s.sessions[childID] = &conversation{meta: meta, loaded: true}
		s.mu.Unlock()
		s.workers.queue = append(s.workers.queue, jobID)
		return cloneWorkerView(entry.record.View), true, nil
	}()
	parent.writes.Unlock()
	s.admissions.RUnlock()
	if admitErr != nil {
		return view, admitErr
	}
	if !fresh {
		return view, nil
	}
	s.scheduleWorkers()
	s.publishWorker(view)
	return view, nil
}

func (s *Service) scheduleWorkers() {
	var start []string
	s.workers.mu.Lock()
	counts := map[workerLane]int{}
	for _, entry := range s.workers.jobs {
		if entry.running {
			counts[s.workerLane(entry.record.View.ParentSessionID, entry.record.View.Depth, entry.record.Request)]++
		}
	}
	kept := s.workers.queue[:0]
	for _, id := range s.workers.queue {
		entry := s.workers.jobs[id]
		if entry == nil || entry.record.View.State != "queued" {
			continue
		}
		lane := s.workerLane(entry.record.View.ParentSessionID, entry.record.View.Depth, entry.record.Request)
		if s.workers.closed || counts[lane] >= maxRunningWorkers {
			kept = append(kept, id)
			continue
		}
		counts[lane]++
		entry.running = true
		s.workers.running++
		start = append(start, id)
	}
	s.workers.queue = kept
	s.workers.mu.Unlock()
	for _, id := range start {
		go s.runWorker(id)
	}
}

func (s *Service) runWorker(jobID string) {
	s.workers.mu.Lock()
	entry := s.workers.jobs[jobID]
	if entry == nil {
		s.workers.running--
		s.workers.mu.Unlock()
		return
	}
	record := entry.record
	s.workers.mu.Unlock()
	parent, err := s.lookup(record.View.ParentSessionID)
	if err != nil {
		s.failWorkerBeforeAdmission(jobID, "owner_missing", err)
		return
	}

	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		s.finishWorkerRun(jobID)
		return
	}
	parent.writes.Lock()
	s.workers.mu.Lock()
	entry = s.workers.jobs[jobID]
	if entry == nil || entry.record.View.State != "queued" {
		s.workers.mu.Unlock()
		parent.writes.Unlock()
		s.admissions.RUnlock()
		s.finishWorkerRun(jobID)
		return
	}
	now := time.Now().UTC()
	entry.record.View.State, entry.record.View.StartedAt = "running", &now
	if saveErr := s.saveWorkerLocked(entry); saveErr != nil {
		entry.record.View.State, entry.record.View.Cause, entry.record.View.Error = "failed", "storage_error", saveErr.Error()
		entry.record.View.FinishedAt = &now
		entry.finish()
		failedView := cloneWorkerView(entry.record.View)
		s.workers.mu.Unlock()
		parent.writes.Unlock()
		s.admissions.RUnlock()
		s.publishWorker(failedView)
		s.finishWorkerRun(jobID)
		return
	}
	request := entry.record.Request
	child := entry.record.View.Child
	packet, _, _ := canonicalWorkerPacket(request)
	s.workers.mu.Unlock()
	receipt, admitErr := s.admitPrepared(child.SessionID, SendRequest{RequestID: child.RequestID, Text: string(packet), Provider: request.Provider, Model: request.Model, Effort: request.Effort}, inference.ProfileAgent, true)
	s.workers.mu.Lock()
	entry = s.workers.jobs[jobID]
	if admitErr == nil {
		entry.record.View.Child.TurnID = receipt.TurnID
		s.saveWorkerOrLogLocked(entry)
	}
	s.workers.mu.Unlock()
	parent.writes.Unlock()
	s.admissions.RUnlock()
	if admitErr != nil {
		s.failWorkerBeforeAdmission(jobID, "child_admission", admitErr)
		return
	}
	s.workers.mu.Lock()
	published := cloneWorkerView(s.workers.jobs[jobID].record.View)
	s.workers.mu.Unlock()
	s.publishWorker(published)
	s.waitWorkerChild(jobID, child.SessionID, receipt.TurnID)
}

func (s *Service) failWorkerBeforeAdmission(jobID, cause string, failure error) {
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		s.finishWorkerRun(jobID)
		return
	}
	s.workers.mu.Lock()
	entry := s.workers.jobs[jobID]
	if entry != nil && !workerTerminal(entry.record.View.State) {
		now := time.Now().UTC()
		entry.record.View.State, entry.record.View.Cause, entry.record.View.Error = "failed", cause, failure.Error()
		entry.record.View.FinishedAt = &now
		entry.record.View.Result = WorkerResult{State: "failed", Cause: cause}
		s.saveWorkerOrLogLocked(entry)
		entry.finish()
	}
	var view WorkerView
	if entry != nil {
		view = cloneWorkerView(entry.record.View)
	}
	s.workers.mu.Unlock()
	s.admissions.RUnlock()
	if entry != nil {
		s.publishWorker(view)
		s.retireServiceSession(view.Child.SessionID)
	}
	s.finishWorkerRun(jobID)
}

func (s *Service) waitWorkerChild(jobID, childID, turnID string) {
	child, err := s.lookup(childID)
	if err == nil {
		child.mu.Lock()
		var done <-chan struct{}
		if child.active != nil && child.active.id == turnID {
			done = child.active.done
		}
		child.mu.Unlock()
		if done != nil {
			<-done
		}
	}
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		s.finishWorkerRun(jobID)
		return
	}
	s.workers.mu.Lock()
	entry := s.workers.jobs[jobID]
	if entry != nil {
		view, _, childErr := s.workerChildView(entry.record)
		if childErr != nil {
			now := time.Now().UTC()
			entry.record.View.State, entry.record.View.Cause, entry.record.View.Error = "failed", "worker_storage", childErr.Error()
			entry.record.View.FinishedAt = &now
			entry.record.View.Result.Uncertain = true
		} else if view.Result.Durable {
			entry.record.View = view
		} else {
			now := time.Now().UTC()
			entry.record.View.State, entry.record.View.Cause = "failed", "child_terminal_storage"
			entry.record.View.Error = "worker child has no durable terminal result"
			entry.record.View.FinishedAt = &now
			entry.record.View.Result = view.Result
			entry.record.View.Result.State = "failed"
			entry.record.View.Result.Cause = "child_terminal_storage"
			entry.record.View.Result.Uncertain = true
		}
		if err := s.saveWorkerLocked(entry); err != nil {
			entry.record.View.State, entry.record.View.Cause, entry.record.View.Error = "failed", "storage_error", err.Error()
			entry.record.View.Result.Uncertain = true
		}
		entry.finish()
	}
	var view WorkerView
	if entry != nil {
		view = cloneWorkerView(entry.record.View)
	}
	s.workers.mu.Unlock()
	s.admissions.RUnlock()
	if entry != nil {
		s.publishWorker(view)
	}
	s.retireServiceSession(childID)
	s.finishWorkerRun(jobID)
}

func (s *Service) finishWorkerRun(jobID string) {
	s.workers.mu.Lock()
	if entry := s.workers.jobs[jobID]; entry != nil && entry.running {
		entry.running = false
		s.workers.running--
	}
	s.workers.mu.Unlock()
	s.scheduleWorkers()
}

// workerChildView projects an open child. A child never written, or not
// opened in this process, leaves the job record as the result: proofs open
// and load the child first when they need it. It never reads the child, so
// callers may hold the worker lock.
func (s *Service) workerChildView(record workerRecord) (WorkerView, bool, error) {
	view := cloneWorkerView(record.View)
	child := s.peek(view.Child.SessionID)
	if child == nil {
		return view, false, nil
	}
	parentOwner, ownerErr := s.SessionOwner(view.ParentSessionID)
	if ownerErr != nil || metaAgentOwner(child.meta) != parentOwner {
		return view, false, &Error{Code: "storage", Detail: "worker child owner differs from parent"}
	}
	child.mu.Lock()
	internal := child.meta.Internal
	expectedKind, expectedMode, expectedSystem := "worker", "", workerSystem
	systemBound := true
	if record.Request.ToolScope == workerToolScopeAgent {
		expectedKind, expectedMode, expectedSystem = "subagent", record.ChildMode, record.ChildSystem
		// A pinned child runs under the current root of its pinned flow, as
		// every pinned conversation does: its flow binds it, not the
		// system text saved with the job or the child.
		systemBound = record.ChildFlow == nil
	}
	if internal == nil || internal.Kind != expectedKind || internal.JobID != view.ID || internal.ParentSessionID != view.ParentSessionID ||
		internal.ParentTurnID != view.ParentTurnID || internal.ParentStepID != view.ParentStepID || internal.RequestID != view.Child.RequestID ||
		child.meta.Mode != expectedMode || systemBound && child.meta.System != expectedSystem || record.Request.ToolScope == workerToolScopeAgent && (!reflect.DeepEqual(child.meta.Flow, record.ChildFlow) || internal.Depth != view.Depth) {
		child.mu.Unlock()
		return view, false, &Error{Code: "storage", Detail: "worker child ownership differs from durable job"}
	}
	if len(child.turns) > 1 {
		child.mu.Unlock()
		return view, false, &Error{Code: "storage", Detail: "worker child contains unexpected additional turns"}
	}
	var turn Turn
	if len(child.turns) == 1 {
		turn = child.turns[0]
	}
	if child.storageError != "" {
		child.mu.Unlock()
		return view, false, &Error{Code: "storage", Detail: "worker child durable state is unavailable: " + child.storageError}
	}
	durable := turn.ID != "" && child.durable >= turn.Revision
	if turn.ID != "" {
		packet, _, _ := canonicalWorkerPacket(record.Request)
		if turn.Number != 1 || turn.RequestID != view.Child.RequestID || (view.Child.TurnID != "" && turn.ID != view.Child.TurnID) ||
			(view.Child.CallID != "" && turn.CompletionID != view.Child.CallID) || turn.Text != string(packet) || turn.Provider != view.Provider ||
			turn.Model != view.Model || turn.Effort != view.Effort || turn.RequestedProfile != view.Profile || turn.Mode != expectedMode {
			child.mu.Unlock()
			return view, false, &Error{Code: "storage", Detail: "worker child turn differs from durable job"}
		}
		if child.active != nil && child.active.id == turn.ID {
			live := child.live
			view.Live = &live
		}
	}
	child.mu.Unlock()
	if turn.ID == "" {
		return view, false, nil
	}
	view.Child.TurnID, view.Child.CallID = turn.ID, turn.CompletionID
	view.Result.State, view.Result.Cause = turn.State, turn.Cause
	view.Result.Output, view.Result.OutputTruncated = clipUTF8(turn.Output, viewFieldBytes)
	view.Result.Draft, view.Result.DraftTruncated = clipUTF8(turn.Draft, viewFieldBytes)
	view.Result.Durable = durable && turn.State != "running"
	view.Result.Uncertain = turn.State != "running" && (!durable || turn.State == "interrupted" && turn.CompletionID != "")
	view.Result.FinishReason, view.Result.ReportedModel = turn.FinishReason, turn.ReportedModel
	view.Result.Usage, view.Result.Capacity = turn.Usage, turn.Capacity.Clone()
	view.Result.DurationMS, view.Result.ElapsedMS = turn.DurationMS, turn.ElapsedMS
	if turn.State == "running" {
		return cloneWorkerView(view), false, nil
	}
	view.State, view.Cause, view.Error, view.FinishedAt = turn.State, turn.Cause, turn.Error, turn.FinishedAt
	field := "output"
	if turn.Output == "" {
		field = "draft"
	}
	view.Result.Ref = &WorkerResultRef{SessionID: view.Child.SessionID, TurnID: turn.ID, Field: field}
	return cloneWorkerView(view), true, nil
}

func (s *Service) projectedWorkerView(record workerRecord) (WorkerView, error) {
	// A finished memory or optimization job is its record, with or without a
	// child session (internal_sessions.go); observing it reads nothing.
	if serviceWorkerRequest(record.Request) && workerTerminal(record.View.State) {
		return cloneWorkerView(record.View), nil
	}
	view, _, err := s.workerChildView(record)
	if err != nil {
		return WorkerView{}, err
	}
	// Child observation may expose a durable result before the job ledger has
	// committed its terminal state. The job state always comes from that ledger.
	view.State, view.Cause, view.Error = record.View.State, record.View.Cause, record.View.Error
	view.StartedAt, view.FinishedAt = record.View.StartedAt, record.View.FinishedAt
	view.Durable, view.Replayed = record.View.Durable, record.View.Replayed
	view.Result.Uncertain = view.Result.Uncertain || record.View.Result.Uncertain
	return cloneWorkerView(view), nil
}

func (s *Service) GetJob(parentSessionID, jobID string) (WorkerView, error) {
	s.ensureWorkerRecovery(parentSessionID)
	s.workers.mu.Lock()
	entry := s.workers.jobs[jobID]
	if entry == nil || entry.record.View.ParentSessionID != parentSessionID {
		s.workers.mu.Unlock()
		return WorkerView{}, &Error{Code: "not_found", Detail: "worker job not found"}
	}
	record := entry.record
	s.workers.mu.Unlock()
	return s.projectedWorkerView(record)
}

// StopJob stops one subtask and what it started. The answer that started it may
// have ended long before.
func (s *Service) StopJob(parentSessionID, jobID string) (WorkerView, error) {
	view, err := s.GetJob(parentSessionID, jobID)
	if err != nil {
		return WorkerView{}, err
	}
	if view.Purpose != "" { // the host's own job
		return WorkerView{}, &Error{Code: "not_found", Detail: "worker job not found"}
	}
	parent, err := s.lookup(parentSessionID)
	if err != nil {
		return WorkerView{}, err
	}
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return WorkerView{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	parent.writes.Lock()
	events := s.stopWorkerRequestsOwnedLocked(parentSessionID, view.ParentTurnID, map[string]bool{view.RequestID: true}, "user_stop")
	parent.writes.Unlock()
	s.admissions.RUnlock()
	for _, event := range events {
		s.publishWorker(event)
	}
	return s.GetJob(parentSessionID, jobID)
}

func (s *Service) ListJobs(parentSessionID string, limit int) ([]WorkerView, error) {
	parent, err := s.lookup(parentSessionID)
	if err != nil {
		return nil, err
	}
	parent.mu.Lock()
	internal := systemWorker(parent.meta)
	parent.mu.Unlock()
	if internal {
		return nil, &Error{Code: "not_found", Detail: "worker owner not found"}
	}
	s.ensureWorkerRecovery(parentSessionID)
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	s.workers.mu.Lock()
	records := make([]workerRecord, 0)
	for _, entry := range s.workers.jobs {
		if entry.record.View.ParentSessionID == parentSessionID {
			records = append(records, entry.record)
		}
	}
	s.workers.mu.Unlock()
	sort.Slice(records, func(i, j int) bool {
		if records[i].View.CreatedAt.Equal(records[j].View.CreatedAt) {
			return records[i].View.ID > records[j].View.ID
		}
		return records[i].View.CreatedAt.After(records[j].View.CreatedAt)
	})
	if len(records) > limit {
		records = records[:limit]
	}
	out := make([]WorkerView, 0, len(records))
	for _, record := range records {
		view, err := s.projectedWorkerView(record)
		if err != nil {
			// One job without a readable conversation must not hide the others.
			view = cloneWorkerView(record.View)
			view.Error, _ = clipUTF8("its conversation is unavailable: "+err.Error(), 1024)
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *Service) WaitJob(ctx context.Context, parentSessionID, jobID string) (WorkerView, error) {
	s.ensureWorkerRecovery(parentSessionID)
	s.workers.mu.Lock()
	entry := s.workers.jobs[jobID]
	if entry == nil || entry.record.View.ParentSessionID != parentSessionID {
		s.workers.mu.Unlock()
		return WorkerView{}, &Error{Code: "not_found", Detail: "worker job not found"}
	}
	done := entry.done
	s.workers.mu.Unlock()
	select {
	case <-done:
		return s.GetJob(parentSessionID, jobID)
	case <-ctx.Done():
		return WorkerView{}, ctx.Err()
	}
}

func (s *Service) publishWorker(view WorkerView) {
	parent, err := s.lookup(view.ParentSessionID)
	if err != nil {
		return
	}
	parent.mu.Lock()
	revision := parent.revision
	parent.mu.Unlock()
	s.publish(Event{SessionID: view.ParentSessionID, TurnID: view.ParentTurnID, Revision: revision})
}

// stopWorkersOwnedLocked is called while the exact parent conversation's
// writes lock is held, serializing queued child admission with parent Stop.
func (s *Service) stopWorkersOwnedLocked(parentSessionID, parentTurnID string) []WorkerView {
	return s.stopWorkerRequestsOwnedLocked(parentSessionID, parentTurnID, nil, "parent_stop")
}

// A non-nil request set restricts cancellation to exact owned jobs. The caller
// holds parent.writes, serializing both job creation and child admission.
func (s *Service) stopWorkerRequestsOwnedLocked(parentSessionID, parentTurnID string, requestIDs map[string]bool, cause string) []WorkerView {
	var cancel []WorkerChildRef
	var events []WorkerView
	matches := func(view WorkerView) bool {
		return view.ParentSessionID == parentSessionID && view.ParentTurnID == parentTurnID &&
			(requestIDs == nil || requestIDs[view.RequestID])
	}
	s.workers.mu.Lock()
	kept := s.workers.queue[:0]
	for _, id := range s.workers.queue {
		entry := s.workers.jobs[id]
		if entry == nil || !matches(entry.record.View) {
			kept = append(kept, id)
		}
	}
	s.workers.queue = kept
	for _, entry := range s.workers.jobs {
		view := &entry.record.View
		if entry.needsRecovery || !matches(*view) {
			continue
		}
		if workerTerminal(view.State) {
			// A completed subagent may still own live descendants: ordinary
			// completion deliberately does not cancel accepted child jobs.
			// Follow that durable branch without changing its terminal result.
			if view.ToolScope == workerToolScopeAgent && view.Child.TurnID != "" {
				cancel = append(cancel, view.Child)
			}
			continue
		}
		now := time.Now().UTC()
		if view.State == "queued" {
			view.State, view.Cause, view.FinishedAt = "interrupted", cause, &now
			view.Result = WorkerResult{State: "interrupted", Cause: cause, Durable: true}
			s.saveWorkerOrLogLocked(entry)
			entry.finish()
		} else {
			view.State, view.Cause = "stopping", cause
			s.saveWorkerOrLogLocked(entry)
			cancel = append(cancel, view.Child)
		}
		events = append(events, cloneWorkerView(*view))
	}
	s.workers.mu.Unlock()
	for _, childRef := range cancel {
		// A child not open in this process runs nothing; do not read it here.
		child := s.peek(childRef.SessionID)
		if child == nil {
			continue
		}
		child.writes.Lock()
		child.mu.Lock()
		childTurn := childRef.TurnID
		if child.active != nil && (childRef.TurnID == "" || child.active.id == childRef.TurnID) {
			childTurn = child.active.id
			child.active.cause = cause
			child.active.cancel()
		}
		child.mu.Unlock()
		if childTurn != "" {
			events = append(events, s.stopWorkerRequestsOwnedLocked(childRef.SessionID, childTurn, nil, cause)...)
		}
		child.writes.Unlock()
	}
	return events
}

func (s *Service) closeWorkers() {
	s.workers.mu.Lock()
	s.workers.closed = true
	for _, entry := range s.workers.jobs {
		if !workerTerminal(entry.record.View.State) {
			entry.record.View.State, entry.record.View.Cause = "interrupted", "server_shutdown"
			entry.record.View.Durable = false
			entry.finish()
		}
	}
	s.workers.queue = nil
	s.workers.mu.Unlock()
}
