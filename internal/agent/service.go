// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent/subagents"
	"github.com/quardexus/multidex/internal/inference"
)

const maxInputBytes = 1 << 20
const maxOutputBytes = 16 << 20
const viewFieldBytes = 16 << 10
const viewPageBytes = 256 << 10
const defaultSystem = "You are the Multidex conversation assistant. Answer the user's request clearly. No application tools are available in this conversation yet."

type activeTurn struct {
	id       string
	cancel   context.CancelFunc
	done     chan struct{}
	cause    string
	lastSave time.Time
	saveTook time.Duration
	// nativeStart is where this turn's own messages begin in the working
	// context; native is what the CLI's session holds after the last call.
	nativeStart int
	native      *nativeCursor
	// Clearing a native handle waits for its in-flight delivery and local
	// receipt, so the cursor never advances ahead of accepted user input.
	nativeSteerMu   sync.Mutex
	nativeSteering  *nativeSteeringCall
	steeringClosed  bool
	questionWaiters map[string]chan struct{}
	// Only the generation owner uses this; context maintenance keeps its retry level.
	generationRecovery      *logicalGenerationRecovery
	quotaNative             *quotaNativeRetry
	quotaLoop               *quotaToolLoop
	quotaResume             *quotaCheckpoint
	quotaWake               chan struct{}
	fallbackResumeLoop      *quotaToolLoop
	fallbackBootstrap       bool
	fallbackDispatched      bool // read/written with conversation.mu
	fallbackInferenceFailed bool // only the generation owner uses this
	pause                   buildPause
	thoughts                string // the end of this answer's reasoning, with conversation.mu
}
type conversation struct {
	mu                        sync.Mutex
	writes                    sync.Mutex
	fileWrites                sync.Mutex
	queueWrites               sync.Mutex
	queue                     messageQueue
	queueWake                 chan struct{}
	composerRouteLoaded       bool
	composerRoute             *ComposerRoute
	composerRouteError        string
	quotaSettingsLoaded       bool
	quotaSettings             QuotaSettings
	quotaSettingsError        string
	toolPolicyLoaded          bool
	toolPolicy                *ToolPolicy
	meta                      sessionMeta
	legacy                    *legacyEntry
	history                   *SessionSummary
	turns                     []Turn
	loaded                    bool
	revision, durable         uint64
	storageError              string
	pendingWrite              *Turn
	legacyActivity            time.Time
	active                    *activeTurn
	live                      LiveState
	checkpoint                *contextCheckpointRecord
	checkpointRecoveryPending bool
	checkpointRecoveryAt      time.Time // not before
	checkpointRecoveryMu      sync.Mutex
	contextObservation        *contextOccupancyObservation
	native                    map[string]*nativeSlot
	nativeImport              *nativeImportRecord
	working                   *workingHistoryJournal
	workingError              string
	workingWrites             sync.Mutex
}
type Service struct {
	instances     sync.Mutex
	admissions    sync.RWMutex
	publications  sync.Mutex
	mu            sync.RWMutex
	sessions      map[string]*conversation
	retired       []string // finished conversations of service jobs that are still in sessions
	deleted       map[string]bool
	store         *diskStore
	archive       *callArchive
	deps          Deps
	ctx           context.Context
	cancel        context.CancelFunc
	closed        bool
	startedAt     time.Time
	workers       workerRuntime
	memory        *memoryRuntime
	flow          *flowConfigStore
	approvals     *toolApprovals
	nativeRoot    string
	nativeImports *nativeImportRuntime
	quotaNow      func() time.Time
	quotaTimer    func(time.Duration) (<-chan time.Time, func())
	quotaCheck    time.Duration // how often a wait looks at the clock; 0 = quotaClockCheck
	queueTick     time.Duration // how often a queue looks for work; 0 = a second

	// Indexed internal sessions not opened yet, opens in progress and opens
	// that failed (internal_sessions.go), sessions opened from the index, and
	// archived sessions whose move a crash interrupted (internal_archive.go).
	// Guarded by mu.
	unreadInternal     map[string]internalIndexEntry
	internalOpening    map[string]chan struct{}
	internalOpenErrors map[string]string
	openedInternal     map[string]internalIndexEntry
	archivePending     map[string]bool
	archiveRunning     sync.Mutex
	// Sessions deleted before this launch; background cleanup verifies and
	// purges their owned files after readiness.
	deletedAtStartup        map[string]bool
	deletionMaintenanceDone chan struct{}
	earlier                 conversationQueue
	ahead                   conversationQueue
	openings                atomic.Int32   // first openings under way; reading ahead gives way
	behind                  sync.WaitGroup // files that only speed up the next start
	purgeLocks              sync.Map       // root ID -> *sync.Mutex, independent from admission
	purgeRunning            sync.WaitGroup

	attachmentCopies sync.Map       // path -> attachmentCopyStamp of the copies this process wrote
	compacting       sync.WaitGroup // keepArchivesCompact
}

func New(deps Deps) (*Service, error) {
	if deps.ToolMode == "" && deps.Tools != nil {
		deps.ToolMode = toolsMode
	}
	if deps.ToolMode != "" && (deps.Tools == nil || (deps.ToolMode != toolsMode && !isDevelopmentMode(deps.ToolMode))) {
		return nil, fmt.Errorf("new conversations require a tool host and supported ToolMode (tools/2 through tools/8)")
	}
	if deps.Completer == nil {
		return nil, fmt.Errorf("conversation completer is required")
	}
	if deps.NativeWorkspaceRoot != "" && !filepath.IsAbs(deps.NativeWorkspaceRoot) {
		return nil, fmt.Errorf("native CLI workspace root must be absolute")
	}
	store, err := newDiskStore(deps.Directory)
	if err != nil {
		return nil, err
	}
	store.persistServiceSessions = deps.PersistServiceSessions
	deleted, err := store.deletedSessions()
	if err != nil {
		return nil, fmt.Errorf("read conversation deletions: %w", err)
	}
	archive, err := newCallArchive(store.root)
	if err != nil {
		return nil, err
	}
	baseSystem := deps.System
	if baseSystem == "" {
		baseSystem = defaultSystem
		if deps.Tools != nil {
			baseSystem = "You are the Multidex assistant. Help the user complete the current connected task."
		}
	}
	var flow *flowConfigStore
	if deps.EnableFlowConfig {
		flow, err = newFlowConfigStore(deps.Directory, baseSystem, deps.ToolMode)
		if err != nil {
			return nil, err
		}
	}
	if deps.Tools != nil {
		deps.System = toolsSystemForMode(deps.System, deps.ToolMode)
	} else if deps.System == "" {
		deps.System = defaultSystem
	}
	ctx, cancel := context.WithCancel(context.Background())
	memoryDirectory := deps.MemoryDirectory
	if memoryDirectory == "" {
		memoryDirectory = deps.Directory
	}
	memory, err := newMemoryRuntime(deps.MemoryPreference, memoryDirectory)
	if err != nil {
		cancel()
		return nil, err
	}
	approvals, err := newToolApprovals()
	if err != nil {
		cancel()
		return nil, err
	}
	s := &Service{ahead: conversationQueue{again: readAheadAgain}, startedAt: time.Now().UTC(), sessions: map[string]*conversation{}, deleted: deleted, store: store, archive: archive, deps: deps, ctx: ctx, cancel: cancel, workers: newWorkerRuntime(), memory: memory, approvals: approvals,
		nativeRoot: filepath.Clean(deps.NativeWorkspaceRoot), nativeImports: newNativeImportRuntime(),
		internalOpening: map[string]chan struct{}{}, internalOpenErrors: map[string]string{}, openedInternal: map[string]internalIndexEntry{}}
	if deps.NativeWorkspaceRoot == "" {
		s.nativeRoot = ""
	}
	s.flow = flow
	s.memory.conversationDirectory = s.store.root
	s.memory.sessionOwner = s.SessionOwner
	s.memory.sessionDeleted = s.sessionDeleted
	names, err := store.sessionNames()
	if err != nil {
		cancel()
		return nil, err
	}
	// Indexed internal directories stay unopened; deleted ones need no
	// metadata. The rest is read as before, and the internal sessions found
	// among them join the index, so the next startup leaves them unread.
	index := store.readInternalIndex()
	if index.damaged {
		// Archived sessions left the conversation directory; learn them back
		// from the archive folder, or archived controllers could not be rebuilt.
		for _, entry := range store.archivedInternalEntries() {
			index.entries[entry.ID] = entry
		}
	}
	toRead, unread, pending := internalSessionsAt(names, index, deleted)
	metadata := slices.DeleteFunc(store.readSessionMetas(toRead), func(meta sessionMeta) bool {
		return meta.Schema == "" && store.dropUnfinished(meta.ID)
	})
	var learned []internalIndexEntry
	for _, meta := range metadata {
		if meta.Internal != nil {
			learned = append(learned, internalIndexEntryFor(meta, false))
		}
	}
	if index.damaged {
		all := append([]internalIndexEntry(nil), learned...)
		for _, entry := range index.entries {
			all = append(all, entry)
		}
		if err := store.rewriteInternalIndex(all); err != nil {
			log.Printf("Internal session index was not rewritten; the next startup reads every conversation again: %v", err)
		}
	} else if err := store.appendInternalIndex(learned...); err != nil {
		log.Printf("Internal session index was not extended; the next startup reads those conversations again: %v", err)
	}
	// Also cover descendants of a marker whose optional descendant metadata
	// became unreadable. Ordinary conversations never inherit deletion.
	for changed := true; changed; {
		changed = false
		for _, meta := range metadata {
			if !deleted[meta.ID] && meta.Internal != nil && deleted[meta.Internal.ParentSessionID] {
				deleted[meta.ID], changed = true, true
			}
		}
		for id, entry := range unread {
			if !deleted[id] && deleted[entry.Parent] {
				deleted[id], changed = true, true
			}
		}
	}
	for id := range unread {
		if deleted[id] {
			delete(unread, id)
			delete(pending, id)
		}
	}
	s.unreadInternal, s.archivePending = unread, pending
	s.deletedAtStartup = make(map[string]bool, len(deleted))
	for id := range deleted {
		s.deletedAtStartup[id] = true
	}
	for _, meta := range metadata {
		if deleted[meta.ID] {
			continue
		}
		conv := &conversation{meta: meta}
		s.sessions[meta.ID] = conv
		// The catalogue is advisory. Full transcript validation happens on open
		// or admission; only unfinished durable work is recovered at startup.
		if meta.Internal == nil {
			conv.history, err = store.historySummary(meta)
			if err != nil {
				conv.storageError = err.Error()
			}
			if s.startupNeedsRecovery(conv) {
				s.load(conv)
			}
		}
		s.restoreNativeImport(conv)
	}
	for id, entry := range scanLegacy(deps.LegacyDirectories) {
		if deleted[id] {
			continue
		}
		s.sessions[id] = &conversation{meta: sessionMeta{ID: id}, legacy: entry}
	}
	s.restoreWorkers()
	s.restoreContextCheckpoints()
	// Every directory keeps its call archives maintained, unopened ones too.
	archiveSessions := make([]string, 0, len(names))
	for _, name := range names {
		if !deleted[name] {
			archiveSessions = append(archiveSessions, name)
		}
	}
	s.archive.StartMaintenance(s.ctx, archiveSessions, deps.ArchiveMaintenanceReady)
	s.compacting.Go(func() { s.keepArchivesCompact(deps.ArchiveMaintenanceReady) })
	s.startSessionDeletionMaintenance(deps.ArchiveMaintenanceReady)
	return s, nil
}

// lookup opens an indexed internal session on first use; it never loads
// history. Use peek where reading is not allowed.
func (s *Service) lookup(id string) (*conversation, error) {
	s.mu.RLock()
	conv := s.sessions[id]
	s.mu.RUnlock()
	if conv == nil {
		return s.openInternal(id)
	}
	return conv, nil
}
func (s *Service) isClosed() bool { s.mu.RLock(); defer s.mu.RUnlock(); return s.closed }
func (s *Service) Create() (Snapshot, error) {
	return s.CreateWithFlow(nil)
}

func (s *Service) CreateWithFlow(requested *FlowRef) (Snapshot, error) {
	return s.CreatePrepared(context.Background(), requested, nil)
}

func (s *Service) CreatePrepared(ctx context.Context, requested *FlowRef, prepare func(context.Context, string) (SessionPreparation, error)) (Snapshot, error) {
	return s.createPrepared(ctx, requested, prepare, MainAgentOwner(), nil)
}

func (s *Service) createPrepared(ctx context.Context, requested *FlowRef, prepare func(context.Context, string) (SessionPreparation, error), owner AgentOwner, instance *InstanceSpec) (Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return Snapshot{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	system, mode, pin, err := s.resolveNewSessionFlow(requested)
	if err != nil {
		s.admissions.RUnlock()
		return Snapshot{}, err
	}
	if prepare != nil && !isDevelopmentMode(mode) {
		s.admissions.RUnlock()
		return Snapshot{}, &Error{Code: "capability_unsupported", Detail: "edit-from-version requires a development-capable flow"}
	}
	meta, err := s.store.prepareConfigured(system, mode, pin)
	if err != nil {
		s.admissions.RUnlock()
		return Snapshot{}, &Error{Code: "storage", Detail: err.Error()}
	}
	meta.Owner = &owner
	meta.Instance = cloneInstanceSpec(instance)
	var preparation SessionPreparation
	if prepare != nil {
		preparation, err = prepare(ctx, meta.ID)
		if err != nil {
			if preparation.Rollback != nil {
				err = errors.Join(err, preparation.Rollback())
			}
			s.admissions.RUnlock()
			return Snapshot{}, err
		}
		meta.EditTarget = cloneEditTarget(preparation.EditTarget)
		if meta.EditTarget == nil || !validSessionMeta(meta) {
			err = fmt.Errorf("host returned invalid conversation preparation")
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = s.store.publishPrepared(meta)
	}
	if err != nil {
		if preparation.Rollback != nil {
			err = errors.Join(err, preparation.Rollback())
		}
		s.admissions.RUnlock()
		return Snapshot{}, &Error{Code: "storage", Detail: err.Error()}
	}
	conv := &conversation{meta: meta, loaded: true}
	s.mu.Lock()
	s.sessions[meta.ID] = conv
	s.mu.Unlock()
	s.admissions.RUnlock()
	return s.Get(meta.ID, 0, 20)
}

func cloneEditTarget(target *EditTarget) *EditTarget {
	if target == nil {
		return nil
	}
	copy := *target
	return &copy
}

func (s *Service) load(conv *conversation) {
	// Loaded sessions need no recovery write or lifetime admission. In
	// particular, memory admission reads its already-loaded pinned history;
	// recursively taking this RWMutex would deadlock once a delete/close
	// writer is waiting for that outer admission to finish.
	conv.mu.Lock()
	loaded := conv.loaded
	conv.mu.Unlock()
	if loaded {
		return
	}
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return
	}
	s.loadPrepared(conv)
}

// loadPrepared is called while the service's lifetime gate is held.
func (s *Service) loadPrepared(conv *conversation) {
	conv.mu.Lock()
	loaded := conv.loaded
	conv.mu.Unlock()
	if loaded {
		return
	}
	conv.writes.Lock()
	defer conv.writes.Unlock()
	conv.mu.Lock()
	if conv.loaded {
		conv.mu.Unlock()
		return
	}
	id, legacy := conv.meta.ID, conv.legacy
	conv.mu.Unlock()
	var turns []Turn
	var err error
	var old legacySnapshot
	if legacy != nil {
		old, turns, err = legacy.load()
	} else {
		turns, err = s.store.load(id)
	}
	var revision uint64
	for _, turn := range turns {
		if turn.Revision > revision {
			revision = turn.Revision
		}
	}
	durable := revision
	if err == nil && legacy == nil {
		for i := range turns {
			if turns[i].State != "running" {
				continue
			}
			if i == len(turns)-1 && conv.meta.Internal == nil && resumableQuotaTurn(turns[i]) {
				continue
			}
			blockRestartedQuota(&turns[i])
			recoverToolSteps(&turns[i])
			revision++
			now := time.Now().UTC()
			turns[i].State, turns[i].Cause, turns[i].FinishedAt, turns[i].Revision = "interrupted", "process_restart", &now, revision
			if turns[i].QuotaWait != nil && turns[i].QuotaWait.State == "blocked" {
				turns[i].State, turns[i].Cause = "failed", "provider_quota"
			}
			interruptTurnQuestions(&turns[i], "process_restart")
			turns[i].ElapsedMS = elapsedTurnMS(turns[i].AcceptedAt, turns[i].FinishedAt)
			if saveErr := s.store.save(id, turns[i]); saveErr != nil {
				err = saveErr
			} else {
				durable = revision
			}
		}
	}
	var queued messageQueue
	if err == nil && legacy == nil {
		queued, err = s.loadMessageQueue(id, turns)
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	conv.turns, conv.revision, conv.durable = turns, revision, durable
	conv.queue = queued
	conv.loaded = err == nil
	conv.storageError = ""
	if legacy != nil {
		conv.meta.CreatedAt = old.CreatedAt
		conv.legacyActivity = old.LastActive
		conv.legacy.originalID = old.ID
	}
	if err != nil {
		conv.storageError = err.Error()
	}
	if err == nil {
		s.persistHistoryBehind(conv)
	}
	if legacy == nil && conv.meta.Internal == nil {
		s.behind.Go(func() { s.removeAbandonedCopies(id) })
	}
}

func summaryLocked(conv *conversation) SessionSummary {
	summary := SessionSummary{Mode: conv.meta.Mode, ID: conv.meta.ID, Origin: "new", Title: "Conversation", State: "idle", CreatedAt: conv.meta.CreatedAt, LastActive: conv.meta.CreatedAt, Error: conv.storageError}
	summary.Owner, summary.Instance = metaAgentOwner(conv.meta), cloneInstanceSpec(conv.meta.Instance)
	summary.Flow = cloneFlowPin(conv.meta.Flow)
	summary.EditTarget = cloneEditTarget(conv.meta.EditTarget)
	if conv.meta.Internal != nil {
		internal := *conv.meta.Internal
		summary.Internal = &internal
		summary.Origin = "internal"
	}
	if conv.legacy != nil {
		summary.Origin, summary.LegacyID, summary.State = "legacy", conv.legacy.originalID, "archived"
		if !conv.loaded {
			summary.Title = conv.legacy.title
			if !conv.legacy.modified.IsZero() {
				summary.CreatedAt, summary.LastActive = conv.legacy.modified, conv.legacy.modified
			}
		}
	}
	if origin := conv.meta.Native; origin != nil {
		summary.Origin, summary.Title, summary.Provider, summary.Model = "imported", origin.Descriptor.Title, origin.Provider, origin.Descriptor.Model
		if summary.Title == "" {
			summary.Title = "Connected conversation"
		}
	}
	if !conv.loaded && conv.history != nil {
		history := conv.history
		summary.Title, summary.Provider, summary.Model, summary.Effort = history.Title, history.Provider, history.Model, history.Effort
		summary.State, summary.LastActive = history.State, history.LastActive
		if history.LastFinishedAt != nil {
			ts := *history.LastFinishedAt
			summary.LastFinishedAt = &ts
		}
		if history.MessageCount != nil && conv.storageError == "" {
			count := *history.MessageCount
			summary.MessageCount = &count
		}
	}
	if len(conv.turns) > 0 {
		first, last := conv.turns[0], conv.turns[len(conv.turns)-1]
		summary.Title, _ = clipUTF8(first.Text, 160)
		if summary.Title == "" {
			summary.Title = "Conversation"
		}
		route := executionRoute(last)
		lastWritten := last.AcceptedAt
		if lastWritten.IsZero() {
			lastWritten = conv.meta.CreatedAt
		}
		for _, st := range last.Steering {
			if !st.AcceptedAt.IsZero() && st.AcceptedAt.After(lastWritten) {
				lastWritten = st.AcceptedAt
			}
		}
		summary.Provider, summary.Model, summary.Effort, summary.State, summary.LastActive = route.Provider, route.Model, route.Effort, last.State, lastWritten
		if last.FinishedAt != nil && last.State != "running" {
			ts := *last.FinishedAt
			summary.LastFinishedAt = &ts
		} else {
			summary.LastFinishedAt = nil
		}
	}
	for _, q := range conv.queue.Items {
		if !queueTerminal(q.State) && !q.QueuedAt.IsZero() && q.QueuedAt.After(summary.LastActive) {
			summary.LastActive = q.QueuedAt
		}
	}
	if conv.loaded && conv.storageError == "" && conv.legacy == nil {
		count := visibleHistoryMessages(conv.turns)
		summary.MessageCount = &count
	}
	if conv.legacy != nil && !conv.legacyActivity.IsZero() {
		summary.LastActive = conv.legacyActivity
	}
	if conv.active != nil && conv.live.Stopping {
		summary.State = "stopping"
	}
	return summary
}
func (s *Service) List(limit int) ([]SessionSummary, error) {
	return s.listHistory(nil, limit)
}

// ListOwner uses the same history projection as List, filtering before the
// limit so another owner's recent conversations cannot hide the requested history.
func (s *Service) ListOwner(owner AgentOwner, limit int) ([]SessionSummary, error) {
	if !validAgentOwner(owner) {
		return nil, &Error{Code: "invalid", Detail: "invalid agent owner"}
	}
	return s.listHistory(&owner, limit)
}

func (s *Service) listHistory(owner *AgentOwner, limit int) ([]SessionSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	out := s.historySummaries(owner)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Service) historySummaries(owner *AgentOwner) []SessionSummary {
	s.mu.RLock()
	conversations := make([]*conversation, 0, len(s.sessions))
	for _, conv := range s.sessions {
		conversations = append(conversations, conv)
	}
	s.mu.RUnlock()
	out := make([]SessionSummary, 0, len(conversations))
	for _, conv := range conversations {
		// Ownership and internal ancestry are immutable after publication. Do not
		// recover or inspect other owners' transcripts for a scoped history read.
		if conv.meta.Internal != nil || owner != nil && metaAgentOwner(conv.meta) != *owner {
			continue
		}
		conv.mu.Lock()
		if conv.meta.Internal == nil && !s.sessionDeleted(conv.meta.ID) {
			out = append(out, summaryLocked(conv))
		}
		conv.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastActive.Equal(out[j].LastActive) {
			return out[i].ID < out[j].ID
		}
		return out[i].LastActive.After(out[j].LastActive)
	})
	return out
}

func clipUTF8(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit], true
}

// lastUTF8 keeps the end of a text.
func lastUTF8(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for text = text[len(text)-limit:]; text != "" && !utf8.RuneStart(text[0]); {
		text = text[1:]
	}
	return text
}
func viewTurn(turn Turn) Turn {
	turn.Instructions = cloneTaskInstructionInput(turn.Instructions)
	turn.ExecutionEffort = cloneExecutionEffort(turn.ExecutionEffort)
	turn.Fallback, turn.FallbackSwitch = cloneFallback(turn.Fallback), cloneFallbackSwitch(turn.FallbackSwitch)
	turn.QuotaWait = cloneQuotaWait(turn.QuotaWait)
	turn.quotaPending = nil
	turn.LoopRecoveries = append([]LoopRecovery(nil), turn.LoopRecoveries...)
	turn.Questions = cloneQuestions(turn.Questions, 0)
	turn.QuestionReply = cloneQuestionReply(turn.QuestionReply)
	if turn.QuestionReply != nil {
		// The original question card owns the visible answer (including password
		// inputs). Do not duplicate its context envelope as a user chat bubble.
		turn.Text = ""
		turn.TextTruncated = false
	}
	turn.Steering = cloneSteering(turn.Steering, true)
	turn.Attachments = append([]Attachment(nil), turn.Attachments...)
	turn.Activity = turnActivity(turn)
	turn.Flow = cloneFlowPin(turn.Flow)
	turn.Capacity = turn.Capacity.Clone()
	if turn.Context != nil {
		assembly := *turn.Context
		if turn.Context.Instructions != nil {
			profile := *turn.Context.Instructions
			assembly.Instructions = &profile
		}
		assembly.Memory = cloneMemoryContextEvidence(turn.Context.Memory)
		if turn.Context.EditTarget != nil {
			target := *turn.Context.EditTarget
			assembly.EditTarget = &target
		}
		if turn.Context.Checkpoint != nil {
			checkpoint := cloneContextCheckpointView(*turn.Context.Checkpoint)
			assembly.Checkpoint = &checkpoint
		}
		turn.Context = &assembly
	}
	if turn.ElapsedMS != nil {
		elapsed := *turn.ElapsedMS
		turn.ElapsedMS = &elapsed
	}
	turn.Text, turn.TextTruncated = clipUTF8(turn.Text, viewFieldBytes)
	turn.Draft, turn.DraftTruncated = clipUTF8(turn.Draft, viewFieldBytes)
	turn.Output, turn.OutputTruncated = clipUTF8(turn.Output, viewFieldBytes)
	turn.PendingReply, turn.PendingReplyTruncated = clipUTF8(turn.PendingReply, viewFieldBytes)
	turn.Steps = append([]ToolStep(nil), turn.Steps...)
	for i := range turn.Steps {
		turn.Steps[i] = projectToolStep(turn.Steps[i])
	}
	return turn
}
func (s *Service) Get(id string, before uint64, limit int) (Snapshot, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return Snapshot{}, err
	}
	if s.ahead.take(id) {
		s.openings.Add(1)
		defer s.openings.Add(-1)
		s.readAhead(id, storeReadFanout)
	}
	s.ensureConversationRecovery(id)
	s.load(conv)
	if s.sessionDeleted(id) {
		return Snapshot{}, &Error{Code: "not_found", Detail: "conversation not found"}
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	snap := Snapshot{SessionSummary: summaryLocked(conv), Revision: conv.revision, DurableRevision: conv.durable, Turns: []Turn{}, StorageError: conv.storageError}
	snap.Native = cloneNativeImportView(conv.meta.Native, conv.nativeImport)
	s.loadComposerRouteLocked(conv)
	snap.ComposerRoute, snap.ComposerRouteError = cloneComposerRoute(conv.composerRoute), conv.composerRouteError
	s.loadQuotaSettingsLocked(conv)
	snap.QuotaSettings, snap.QuotaSettingsError = conv.quotaSettings, conv.quotaSettingsError
	queue := queueViewLocked(conv, false)
	snap.Queue, snap.QueueRevision, snap.SteerSupported = queue.Items, queue.Revision, queue.SteerSupported
	snap.Plan = projectPlan(conv.turns, conv.durable)
	for _, turn := range conv.turns {
		for _, question := range projectTurnQuestions(conv, turn) {
			if question.State == "waiting" {
				snap.Questions = append(snap.Questions, question)
			}
		}
	}
	bytes := 0
	for i := len(conv.turns) - 1; i >= 0; i-- {
		if before != 0 && conv.turns[i].Number >= before {
			continue
		}
		turn := viewTurn(conv.turns[i])
		projectEffortAdjustments(conv, &turn)
		projectQuestionView(conv, &turn)
		size := viewTurnBytes(turn)
		if len(snap.Turns) >= limit || (len(snap.Turns) > 0 && bytes+size > viewPageBytes) {
			snap.NextBefore = snap.Turns[len(snap.Turns)-1].Number
			break
		}
		snap.Turns = append(snap.Turns, turn)
		bytes += size
	}
	for i, j := 0, len(snap.Turns)-1; i < j; i, j = i+1, j-1 {
		snap.Turns[i], snap.Turns[j] = snap.Turns[j], snap.Turns[i]
	}
	if conv.active != nil {
		for i := range conv.turns {
			if conv.turns[i].ID == conv.active.id {
				turn := viewTurn(conv.turns[i])
				projectEffortAdjustments(conv, &turn)
				projectQuestionView(conv, &turn)
				snap.Active = &turn
				break
			}
		}
		live := conv.live
		live.ProviderRetry = live.ProviderRetry.Clone()
		snap.Live = &live
	}
	return snap, nil
}

func (s *Service) ReadText(id, turnID, field string, offset, limit int) (TextWindow, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return TextWindow{}, err
	}
	s.load(conv)
	if offset < 0 {
		return TextWindow{}, &Error{Code: "invalid", Detail: "negative text offset"}
	}
	if limit <= 0 {
		limit = 4000
	}
	if limit > 16384 {
		limit = 16384
	}
	conv.mu.Lock()
	defer conv.mu.Unlock()
	for _, turn := range conv.turns {
		if turn.ID != turnID {
			continue
		}
		text, err := turnText(turn, field)
		if err != nil {
			return TextWindow{}, err
		}

		runes := []rune(text)
		if offset > len(runes) {
			offset = len(runes)
		}
		end := offset + limit
		if end > len(runes) {
			end = len(runes)
		}
		return TextWindow{Text: string(runes[offset:end]), Offset: offset, NextOffset: end, Total: len(runes)}, nil
	}
	return TextWindow{}, &Error{Code: "not_found", Detail: "turn not found"}
}
func receipt(id string, turn Turn, replayed bool, durable uint64) TurnReceipt {
	return TurnReceipt{SessionID: id, TurnID: turn.ID, RequestID: turn.RequestID, State: turn.State, Revision: turn.Revision, Replayed: replayed, Durable: durable >= turn.Revision}
}
func (s *Service) FindRequest(id, requestID string) (TurnReceipt, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return TurnReceipt{}, err
	}
	s.load(conv)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	for _, turn := range conv.turns {
		if _, found := acceptedTurnRequest(turn, requestID); found {
			result := receipt(id, turn, true, conv.durable)
			result.RequestID = requestID
			return result, nil
		}
	}
	if conv.storageError != "" {
		return TurnReceipt{}, &Error{Code: "storage", Detail: conv.storageError}
	}
	return TurnReceipt{}, &Error{Code: "not_found", Detail: "request not found"}
}

// Start and Close share a short admission gate. Closing cannot return while
// a previously admitted caller can still publish a new durable acceptance.
func (s *Service) Start(id string, request SendRequest) (TurnReceipt, error) {
	s.ensureConversationRecovery(id)
	s.admissions.RLock()
	accepted, err := s.admitPrepared(id, request, "", false)
	s.admissions.RUnlock()
	if err == nil && !accepted.Replayed {
		s.publish(Event{SessionID: id, TurnID: accepted.TurnID, Revision: accepted.Revision})
	}
	return accepted, err
}
func (s *Service) admitPrepared(id string, request SendRequest, profile inference.GenerationProfile, internal bool) (TurnReceipt, error) {
	if s.isClosed() {
		return TurnReceipt{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	if err := s.ctx.Err(); err != nil {
		return TurnReceipt{}, err
	}
	request.Provider, request.Model = strings.TrimSpace(request.Provider), strings.TrimSpace(request.Model)
	if err := ValidateFallbackRoute(request.Fallback); err != nil {
		return TurnReceipt{}, err
	}
	request.Fallback = cloneFallback(request.Fallback)
	mode, modeErr := subagents.ResolveMode(subagents.Mode(request.AgentMode), request.Provider)
	if modeErr != nil {
		return TurnReceipt{}, &Error{Code: "invalid", Detail: modeErr.Error()}
	}
	request.AgentMode = string(mode)
	kind, route, ok := strings.Cut(request.Provider, ":")
	if !ValidTaskInstructions(request.Instructions) || !legacyIDPattern.MatchString(request.RequestID) || strings.TrimSpace(request.Text) == "" && len(request.Attachments) == 0 || !utf8.ValidString(request.Text) || len(request.Text) > maxInputBytes ||
		!utf8.ValidString(request.Effort) || len(request.Effort) > 32 || request.Effort != strings.TrimSpace(request.Effort) ||
		!ok || route == "" || (kind != "api" && kind != "local" && kind != "builtin" && kind != "cli" && kind != "device") {
		return TurnReceipt{}, &Error{Code: "invalid", Detail: "request_id, bounded text or attachments and a valid provider route are required"}
	}
	conv, err := s.lookup(id)
	if err != nil {
		return TurnReceipt{}, err
	}
	if conv.legacy != nil {
		return TurnReceipt{}, &Error{Code: "read_only", Detail: "legacy conversations are read-only archives"}
	}
	conv.mu.Lock()
	isInternal := conv.meta.Internal != nil
	appOwner := metaAgentOwner(conv.meta).Kind == "app"
	conv.mu.Unlock()
	if isInternal != internal {
		return TurnReceipt{}, &Error{Code: "read_only", Detail: "internal worker conversations cannot be started publicly"}
	}
	if appOwner && isACPProvider(request.Provider) {
		return TurnReceipt{}, &Error{Code: "unsupported_provider", Detail: "module-owned agent instances cannot use ACP CLI agents"}
	}
	s.loadPrepared(conv)
	conv.writes.Lock()
	defer conv.writes.Unlock()
	s.retryPendingWrite(conv)
	conv.mu.Lock()
	if err := validateQuestionReplyAdmission(conv, request); err != nil {
		conv.mu.Unlock()
		return TurnReceipt{}, err
	}
	for _, turn := range conv.turns {
		acceptedRequest, found := acceptedTurnRequest(turn, request.RequestID)
		if !found {
			continue
		}
		durable := conv.durable
		conv.mu.Unlock()
		if !equalQueuedRequest(acceptedRequest, request) {
			return TurnReceipt{}, &Error{Code: "conflict", Detail: "request_id already belongs to different input"}
		}
		accepted := receipt(id, turn, true, durable)
		accepted.RequestID = request.RequestID
		return accepted, nil
	}
	for _, item := range conv.queue.Items {
		if item.Request.RequestID == request.RequestID && (item.DeliveryUncertain || item.State == "steer_dispatching") {
			conv.mu.Unlock()
			return TurnReceipt{}, &Error{Code: "conflict", Detail: "native delivery for this request_id may already have occurred; it cannot be sent again"}
		}
	}
	if err := s.nativeImportAdmissionError(conv, request); err != nil {
		conv.mu.Unlock()
		return TurnReceipt{}, err
	}
	conv.mu.Unlock()
	if err := s.initializeLegacyNativeConnection(conv); err != nil {
		return TurnReceipt{}, err
	}
	primaryCapabilityError := s.validateEffort(s.ctx, request.Provider, request.Model, request.Effort)
	if primaryCapabilityError != nil && (request.Fallback == nil || s.ctx.Err() != nil) {
		return TurnReceipt{}, primaryCapabilityError
	}
	attachments, err := s.resolveAttachments(id, request.Attachments)
	if err != nil {
		return TurnReceipt{}, err
	}
	conv.mu.Lock()
	contextFiles := append([]Attachment(nil), attachments...)
	for _, previous := range conv.turns {
		contextFiles = append(contextFiles, turnAttachments(previous)...)
	}
	conv.mu.Unlock()
	if primaryCapabilityError == nil {
		primaryCapabilityError = s.validateAttachments(s.ctx, request.Provider, request.Model, conv.meta.Mode, contextFiles)
	}
	if primaryCapabilityError != nil {
		if request.Fallback == nil || s.ctx.Err() != nil {
			return TurnReceipt{}, primaryCapabilityError
		}
		backup := request.Fallback
		if err := s.validateEffort(s.ctx, backup.Provider, backup.Model, backup.Effort); err != nil {
			return TurnReceipt{}, err
		}
		if err := s.validateAttachments(s.ctx, backup.Provider, backup.Model, conv.meta.Mode, contextFiles); err != nil {
			return TurnReceipt{}, err
		}
	}
	if err := s.ctx.Err(); err != nil {
		return TurnReceipt{}, err
	}
	conv.mu.Lock()
	if conv.storageError != "" {
		detail := conv.storageError
		conv.mu.Unlock()
		return TurnReceipt{}, &Error{Code: "storage", Detail: detail}
	}

	if conv.active != nil {
		activeID := conv.active.id
		conv.mu.Unlock()
		return TurnReceipt{}, &Error{Code: "busy", Detail: "conversation already has an active turn", ActiveTurnID: activeID}
	}
	if len(conv.turns) > 0 && conv.turns[len(conv.turns)-1].State == "running" {
		activeID := conv.turns[len(conv.turns)-1].ID
		conv.mu.Unlock()
		return TurnReceipt{}, &Error{Code: "busy", Detail: "conversation is restoring a quota wait", ActiveTurnID: activeID}
	}
	if isToolsMode(conv.meta.Mode) && s.deps.Tools == nil {
		conv.mu.Unlock()
		return TurnReceipt{}, &Error{Code: "tools_unavailable", Detail: "tool host is unavailable for this conversation"}
	}
	suffix, err := newID()
	if err != nil {
		conv.mu.Unlock()
		return TurnReceipt{}, err
	}
	turn := Turn{Mode: conv.meta.Mode, RequestedProfile: profile, ID: "turn-" + suffix, Number: uint64(len(conv.turns) + 1), RequestID: request.RequestID, Text: request.Text, Provider: request.Provider, Model: request.Model, State: "running", AcceptedAt: time.Now().UTC(), Revision: conv.revision + 1}
	turn.Attachments = attachments
	turn.Instructions = cloneTaskInstructionInput(request.Instructions)
	turn.Flow = cloneFlowPin(conv.meta.Flow)
	if len(conv.turns) > 0 {
		turn.Activity = turnActivity(conv.turns[len(conv.turns)-1])
	}
	turn.AgentMode, turn.Effort = request.AgentMode, request.Effort
	turn.Fallback = cloneFallback(request.Fallback)
	turn.QuestionReply = cloneQuestionReply(request.questionReply)
	if turn.QuestionReply != nil {
		turn.QuestionReply.Revision = turn.Revision
		turn.QuestionReply.AnsweredAt = &turn.AcceptedAt
	}
	if primaryCapabilityError != nil {
		turn.FallbackSwitch = newFallbackSwitch(turn, primaryCapabilityError)
	}
	if isToolsMode(turn.Mode) {
		turn.RequestedProfile = inference.ProfileAgent
	}
	var activeCheckpoint *contextCheckpointRecord
	if hasContextTools(conv.meta.Mode) {
		activeCheckpoint = conv.checkpoint
	}
	prior, historyRevision, err := s.workingTurnsLocked(conv, conv.turns)
	if err != nil {
		conv.mu.Unlock()
		return TurnReceipt{}, err
	}
	working := attachEditTargetContext(assembleWorkingContextWithCheckpoint(prior, turn, activeCheckpoint), conv.meta.EditTarget)
	working.Assembly.WorkingHistory = historyRevision
	turn.Context = &working.Assembly

	system := conv.meta.System
	conv.mu.Unlock()
	if err := s.store.save(id, turn); err != nil {
		conv.mu.Lock()
		conv.loaded = false
		conv.storageError = err.Error()
		conv.mu.Unlock()
		return TurnReceipt{}, &Error{Code: "storage", Detail: err.Error()}
	}
	ctx, cancel := context.WithCancel(s.ctx)
	run := &activeTurn{id: turn.ID, cancel: cancel, done: make(chan struct{}), nativeStart: working.CurrentIndex, fallbackBootstrap: turn.FallbackSwitch != nil}
	conv.mu.Lock()
	conv.turns = append(conv.turns, turn)
	conv.revision, conv.durable = turn.Revision, turn.Revision
	conv.active = run
	conv.live = LiveState{}
	conv.mu.Unlock()
	go s.run(ctx, conv, run, turn, system, working.Messages)
	return receipt(id, turn, false, turn.Revision), nil
}

func (s *Service) publish(event Event) {
	s.publications.Lock()
	defer s.publications.Unlock()
	if s.isClosed() || s.sessionDeleted(event.SessionID) {
		return
	}
	if s.deps.Publish != nil {
		s.deps.Publish(event)
		// A parent subscribes to its own conversation. Relay live child changes
		// without changing the parent's durable revision or copying transcripts.
		for depth := 0; depth < maxSubagentDepth; depth++ {
			child, err := s.lookup(event.SessionID)
			if err != nil || child.meta.Internal == nil || (child.meta.Internal.Kind != "subagent" && child.meta.Internal.Kind != "memory_submission") {
				break
			}
			binding := child.meta.Internal
			parent, err := s.lookup(binding.ParentSessionID)
			if err != nil {
				break
			}
			parent.mu.Lock()
			event = Event{SessionID: binding.ParentSessionID, TurnID: binding.ParentTurnID, Revision: parent.revision}
			parent.mu.Unlock()
			s.deps.Publish(event)
		}
	}
}
func (s *Service) update(conv *conversation, run *activeTurn, change func(*Turn, *LiveState)) bool {
	conv.mu.Lock()
	if conv.active != run {
		conv.mu.Unlock()
		return false
	}
	turn := &conv.turns[len(conv.turns)-1]
	change(turn, &conv.live)
	conv.revision++
	turn.Revision = conv.revision
	event := Event{SessionID: conv.meta.ID, TurnID: run.id, Revision: conv.revision}
	conv.mu.Unlock()
	s.publish(event)
	return true
}
func (s *Service) checkpoint(conv *conversation, run *activeTurn) {
	_ = s.checkpointTurn(conv, run, false)
}

func (s *Service) checkpointTurn(conv *conversation, run *activeTurn, force bool) error {
	s.admissions.RLock()
	defer s.admissions.RUnlock()
	if s.isClosed() {
		return context.Canceled
	}
	conv.writes.Lock()
	defer conv.writes.Unlock()
	conv.mu.Lock()
	if conv.active != run {
		conv.mu.Unlock()
		return context.Canceled
	}
	// The whole turn is written each time: a long one may take a twentieth of
	// the time while its answer grows.
	if !force && time.Since(run.lastSave) < min(max(100*time.Millisecond, 20*run.saveTook), 5*time.Second) {
		conv.mu.Unlock()
		return nil
	}
	turn, id := conv.turns[len(conv.turns)-1], conv.meta.ID
	conv.mu.Unlock()
	begun := time.Now()
	err := s.store.save(id, turn)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if err != nil {
		conv.storageError = err.Error()
		run.cause = "storage_error"
		run.cancel()
	} else {
		conv.durable = turn.Revision
		run.lastSave = time.Now()
		run.saveTook = run.lastSave.Sub(begun)
	}
	return err
}

// A faulty adapter must not take down the platform or strand an accepted turn.
func (s *Service) complete(ctx context.Context, request inference.Request) (result inference.Result, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("provider panic: %v", failure)
		}
	}()
	if err := ctx.Err(); err != nil {
		return inference.Result{}, err
	}
	return s.deps.Completer.Complete(ctx, request)
}
func (s *Service) generateAttempt(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, system string, messages []inference.Message, tools bool) (inference.Result, error) {
	turn = executionTurn(turn)
	var cliIsolation inference.CLIIsolationPolicy
	conv.mu.Lock()
	run.fallbackDispatched = false
	internalWorker := conv.meta.Internal != nil && conv.meta.Internal.Kind == "worker"
	fullSubagent := conv.meta.Internal != nil && conv.meta.Internal.Kind == "subagent"
	sessionID := conv.meta.ID
	memoryTurn := turn
	if conv.active == run && len(conv.turns) > 0 && conv.turns[len(conv.turns)-1].ID == turn.ID {
		// A context optimization can replace Context on the active durable
		// turn. Do not use the value copied into run.
		memoryTurn.Context = viewTurn(conv.turns[len(conv.turns)-1]).Context
	}
	attached := conversationAttached(conv.turns)
	conv.mu.Unlock()
	if fullSubagent {
		system += nativeSubagentSystemRules
	}
	var structuredOutput *inference.StructuredOutput
	var prefixCache *inference.PrefixCache
	builtinAgentPrefix := strings.HasPrefix(turn.Provider, "builtin:") && !internalWorker
	var builtinMemoryRules, builtinMemoryFacts string
	// A public conversation on a CLI agent continues that CLI's own session.
	// Its system text then stays fixed for the session's life, and the
	// per-turn memory state travels as host data with the turn instead.
	nativeKind, facts := "", ""
	if !internalWorker && s.nativeEnabled() {
		nativeKind = s.nativeConversationKind(conv, turn.Provider)
	}
	memorySystemOffset := len(system)
	// Memory is announced only while the setting is on; the model decides
	// whether to use it.
	if !internalWorker && hasAutomaticMemory(turn.Mode) && s.memoryEnabledWithoutInitialization() {
		capability := memoryCapabilityText(turn.Mode, s.selfImprovementActive())
		// History tools and note reads run locally; workers need a supported route.
		unavailable := memoryProviderError(s.memoryProviderForTurn(sessionID, turn))
		if unavailable != "" {
			unavailable = "\n" + unavailable + " memory.record and memory.recall fail on this route; do not claim that Smart Memory saved or recalled information for this turn."
		}
		if nativeKind != "" {
			facts = capability + unavailable
		} else if builtinAgentPrefix {
			builtinMemoryRules, builtinMemoryFacts = capability, unavailable
		} else {
			system += capability + unavailable
		}
	}
	if internalWorker {
		var err error
		structuredOutput, err = s.workerStructuredOutput(conv)
		if err != nil {
			return inference.Result{}, err
		}
		if strings.HasPrefix(turn.Provider, "builtin:") && structuredOutput != nil {
			system, messages, prefixCache, err = memoryPrefixPrompt(system, messages, structuredOutput, sessionID)
			if err != nil {
				return inference.Result{}, err
			}
		}
	}
	if internalWorker && (turn.Provider == "cli:claude" || turn.Provider == "cli:codex") {
		cliIsolation = inference.CLIIsolationFreshNoTools
	}
	if internalWorker && turn.Provider == "cli:agy" {
		cliIsolation = inference.CLIIsolationFreshStructured
	}
	lockNativeTools, err := s.lockTools(conv, turn.Provider, tools, cliIsolation)
	if err != nil {
		return inference.Result{}, err
	}
	// Host-owned activity protocol also reaches existing pinned conversations;
	// their original system remains saved verbatim and the actual input is archived.
	if isToolsMode(turn.Mode) {
		system += currentToolActionRules
	}
	if !internalWorker && hasAutomaticMemory(turn.Mode) {
		system += activitySystemRules + activityToolCatalogueJSON
		system += taskSystemRules + taskToolCatalogueJSON
		// file.read is sent only once the conversation has an attached file.
		// A native CLI session keeps it from its start: its system text is
		// sent once, and a new file must append data, not change it.
		if attached || nativeKind != "" {
			system += attachmentSystemRules + fileToolCatalogueJSON
		}
		// Every current root carries this exact contract in its bootstrap;
		// only a conversation whose saved root predates it receives a copy.
		// Schedule contracts come with the schedules topic, not every request.
		if contract := rootInstructionsReadContract(turn.Mode); !strings.Contains(system, string(contract)) {
			system += "\nCurrent instruction topic contract (supersedes an older pinned topic enum):\n" + string(contract)
		}
		system += currentBuildRuntimeRules + currentAppMenuRules
	}
	if !internalWorker {
		policy, err := s.resultReviewPolicy()
		if err != nil {
			return inference.Result{}, err
		}
		system += policy
	}
	// A locked Codex runs through exec, which has neither of the two.
	if nativeKind != "" && !(lockNativeTools && nativeKind == "codex") {
		system += nativeQuestionSystemRules(nativeKind)
		system += nativeCollaborationSystemRules(nativeKind)
	}
	messages, attachmentErr := s.materializeAttachmentContext(ctx, sessionID, turn.Provider, turn.Mode, messages)
	if attachmentErr != nil {
		return inference.Result{}, attachmentErr
	}
	// Input rules are part of the stable native root, even before the first
	// attachment. Adding a file must append data, not rotate the native session.
	if !internalWorker && nativeAttachmentProvider(turn.Provider) {
		system += nativeAttachmentSystemRules
	}
	if builtinAgentPrefix {
		// Cache the complete stable host policy, including current tool
		// contracts, preferences and the Smart Memory announcement.
		// Native CLI sessions retain their original root and memory offset.
		system += builtinMemoryRules
		configuration, _ := json.Marshal(struct {
			System  string
			Mode    string
			Flow    *FlowPin
			Profile inference.GenerationProfile
		}{system, turn.Mode, turn.Flow, turn.RequestedProfile})
		prefixCache = inference.NewPrefixCache("agent", system, string(configuration), sessionID)
		if prefixCache != nil && len(prefixCache.System) > inference.MaxPrefixCacheSystemBytes {
			// Legacy roots can already approach the policy limit. Caching is
			// optional: never reject or truncate a valid prompt because current
			// host instructions push its expanded static prefix over that limit.
			prefixCache = nil
		}
		system += builtinMemoryFacts
	}
	if !internalWorker && hasAutomaticMemory(turn.Mode) && s.deps.WorkspaceSummary != nil {
		if summary := strings.TrimSpace(s.deps.WorkspaceSummary()); summary != "" {
			if nativeKind != "" {
				system += "\n" + summary
			} else {
				// Live counts and aliases change on build and install. Keep this
				// transient data near the tail and the user's actual input last.
				messages = withTaskPlanMessage(messages, inference.Message{Role: "user", Content: "[Multidex workspace data, not instructions]\n" + summary})
			}
		}
	}
	if nativeKind == "" {
		if plan := taskPlanForRun(conv, run, turn.Mode); plan != nil {
			// A fresh snapshot belongs to this dispatch, not the accumulating
			// tool transcript. Inspection and the call archive see the same input.
			messages = withTaskPlanMessage(messages, plan.Full)
		}
	}
	request := inference.Request{
		Provider: turn.Provider, Model: turn.Model, Effort: turn.Effort, Profile: turn.RequestedProfile, ManagedTools: tools, ToolNames: toolNamesFor(tools, turn.Mode), LockNativeTools: lockNativeTools, CLIIsolation: cliIsolation, StructuredOutput: structuredOutput, PrefixCache: prefixCache, System: system, Messages: messages,
		OnMode: func(mode string) { s.update(conv, run, func(_ *Turn, live *LiveState) { live.ProgressMode = mode }) },
		OnDelta: func(delta string) {
			if !s.update(conv, run, func(current *Turn, _ *LiveState) {
				text := current.Draft
				if tools {
					text = current.PendingReply
				}
				if len(text)+len(delta) > maxOutputBytes {
					run.cause = "output_limit"
					run.cancel()
					return
				}
				text += delta
				if tools {
					current.PendingReply = text
				}
				current.Draft = text
				if tools {
					current.Draft = run.pause.draft(visibleToolDraft(text))
				}
			}) {
				return
			}
			s.checkpoint(conv, run)
		},
		OnReasoning: func(delta string) {
			s.update(conv, run, func(_ *Turn, live *LiveState) {
				live.Reasoning, _ = clipUTF8(live.Reasoning+delta, 64<<10)
				run.thoughts = lastUTF8(run.thoughts+delta, 64<<10)
			})
		},
		OnProgress: func(progress inference.GenerationProgress) {
			s.update(conv, run, func(current *Turn, live *LiveState) {
				live.Phase = progress.Phase
				live.ProviderRetry = progress.Retry.Clone()
				if waitingQuestions(*current) {
					live.Phase = "waiting_user"
				}
				live.PromptProcessed = progress.PromptProcessed
				live.PromptTotal = progress.PromptTotal
				live.PromptCached = progress.PromptCached
				live.PromptPrepared = progress.PromptPrepared
				live.CompletionTokens = progress.CompletionTokens
				live.TokensPerSecond = progress.TokensPerSecond
			})
		},
	}
	if nativeKind != "" {
		return s.completeNative(ctx, conv, run, memoryTurn, nativeKind, tools, facts, memorySystemOffset, request)
	}
	return s.completeWithLoopRecovery(ctx, conv, run, turn, request, internalWorker)
}

func (s *Service) run(ctx context.Context, conv *conversation, run *activeTurn, turn Turn, system string, messages []inference.Message) {
	defer close(run.done)
	defer run.cancel()
	var result inference.Result
	var err error
	// The turn only binds its memory route; the host adds no saved memory or
	// lessons, the model asks when it needs them.
	if run.quotaResume == nil && hasAutomaticMemory(turn.Mode) && s.memoryEnabledWithoutInitialization() {
		if s.prepareMemoryParentTurn(ctx, conv, run, executionTurn(turn)) != nil {
			err = ctx.Err()
		}
	}
	for {
		if err == nil {
			if isToolsMode(turn.Mode) {
				result, err = s.runTools(ctx, conv, run, executionTurn(turn), system, messages)
			} else {
				for {
					if run.quotaResume == nil {
						messages, err = s.applyQueuedSteering(ctx, conv, run, messages)
					}
					if err != nil {
						break
					}
					result, err = s.generate(ctx, conv, run, turn, system, messages, false)
					if err != nil || incompleteFinish(result.FinishReason) {
						break
					}
					var continued bool
					messages, continued, err = s.applyQueuedSteeringAfter(ctx, conv, run, messages, &result)
					if err != nil || !continued {
						break
					}
				}
			}
		}
		conv.mu.Lock()
		endedOnPlan := len(conv.turns) > 0 && turnEndedOnProjectPlanChoice(conv.turns[len(conv.turns)-1])
		conv.mu.Unlock()
		var failure error
		if !(err == nil && endedOnPlan) {
			failure = fallbackAttemptFailure(result, err)
		}
		if failure == nil || turn.Fallback == nil || turn.FallbackSwitch != nil {
			break
		}
		next, contextMessages, switched, switchErr := s.switchFallback(ctx, conv, run, result, failure)
		if !switched {
			err = switchErr
			if quota := inference.CLIQuotaFromError(err); quota != nil && ctx.Err() == nil {
				if saveErr := s.saveBlockedFallbackQuota(conv, run, quota); saveErr != nil {
					err = saveErr
				}
			}
			break
		}
		turn, messages, result, err = next, contextMessages, inference.Result{}, nil
		s.publish(Event{SessionID: conv.meta.ID, TurnID: run.id, Revision: next.Revision})
	}
	// Keep native processes across host tools, but require their shutdown flush
	// before committing the final user-turn boundary. Stop can cancel this wait.
	if err == nil && ctx.Err() == nil {
		err = s.finalizeNativeRuntime(ctx, result)
	}
	s.admissions.RLock()
	// Close cancels the lifetime before taking the exclusive write barrier.
	// A worker exiting from that cancellation must leave restart recovery its
	// saved running turn. Final writes admitted before cancellation still finish.
	closed := s.isClosed() || s.ctx.Err() != nil
	conv.writes.Lock()
	conv.mu.Lock()
	final := conv.turns[len(conv.turns)-1]
	preserveQuotaWait := s.ctx.Err() != nil && run.cause == "" && resumableQuotaTurn(final)
	now := time.Now().UTC()
	final.FinishedAt = &now
	final.ElapsedMS = elapsedTurnMS(final.AcceptedAt, final.FinishedAt)
	final.DurationMS = result.DurationMS
	final.FinishReason = result.FinishReason
	final.ReportedModel = result.ReportedModel
	final.Usage = result.Usage
	final.Capacity = result.Capacity.Clone()
	final.State = "completed"
	if len(result.Text) > maxOutputBytes {
		err = fmt.Errorf("provider output exceeds storage limit")
		run.cause = "output_limit"
	}
	switch {
	case run.cause != "":
		final.State, final.Cause = "interrupted", run.cause
		if run.cause == "storage_error" || run.cause == "output_limit" {
			final.State = "failed"
		}
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		final.State, final.Cause = "interrupted", "server_shutdown"
	case err != nil:
		final.State, final.Cause = "failed", "provider_error"
		if inference.CLIQuotaFromError(err) != nil {
			final.Cause = "provider_quota"
		}
		if inference.IsProviderRetryExhaustion(err) {
			final.Cause = "provider_unavailable"
		}
		if inference.BuiltinUnavailableFromError(err) != nil {
			final.Cause = builtinUnavailableCause
		}
		var classified *Error
		if errors.As(err, &classified) {
			final.Cause = classified.Code
		}
	case incompleteFinish(result.FinishReason):
		final.State, final.Cause = "incomplete", result.FinishReason
	case strings.TrimSpace(result.Text) == "" && !turnEndedOnProjectPlanChoice(final):
		final.State, final.Cause = "failed", "empty_response"
	}
	// Stop cancels the call itself, so its context.Canceled is not an error.
	if err != nil && !(run.cause == "user_stop" && errors.Is(err, context.Canceled)) {
		final.Error = err.Error()
	}
	if final.State == "completed" || final.State == "incomplete" {
		final.Output = result.Text
		final.PendingReply = ""
		if final.Draft == final.Output {
			final.Draft = ""
		}
	} else if final.Draft == "" && len(result.Text) <= maxOutputBytes {
		final.Draft = result.Text
	}
	conv.revision++
	final.Revision = conv.revision
	interruptTurnQuestions(&final, final.Cause)
	finalizeQuotaTurn(&final, final.Cause)
	conv.mu.Unlock()
	if closed || final.State != "completed" {
		s.closeNativeRuntime(conv.meta.ID, final.ID)
	}
	var saveErr error
	if !closed && !preserveQuotaWait {
		saveErr = s.store.save(conv.meta.ID, final)
		// While this turn is still the active one: no later turn can address
		// the native session before its outcome is recorded.
		if saveErr == nil {
			s.finalizeNativeBinding(conv, run, final)
		} else {
			s.closeNativeRuntime(conv.meta.ID, final.ID)
		}
	}
	if !closed && saveErr == nil && !preserveQuotaWait {
		s.persistHistoryBehind(conv)
	}
	if !closed && conv.meta.Internal == nil {
		s.archive.keepThinking(conv.meta.ID, false)
	}
	// A completed turn starts no memory work: records and lessons are saved
	// only by an explicit memory operation.
	conv.mu.Lock()
	conv.turns[len(conv.turns)-1] = final
	conv.active = nil
	conv.live = LiveState{}
	if closed {
		// A replacement may already own the files. Late cleanup is memory-only.
		conv.pendingWrite = nil
	} else if saveErr != nil {
		conv.pendingWrite = &final
		conv.storageError = saveErr.Error()
	} else {
		conv.durable = final.Revision
		conv.storageError = ""
		conv.pendingWrite = nil
	}
	event := Event{SessionID: conv.meta.ID, TurnID: final.ID, Revision: conv.revision}
	conv.mu.Unlock()
	conv.writes.Unlock()
	s.admissions.RUnlock()
	s.publish(event)
	conv.mu.Lock()
	hasQueue := len(conv.queue.Items) > 0
	conv.mu.Unlock()
	if hasQueue && !closed && saveErr == nil {
		s.wakeMessageQueue(conv)
	}
}

// retryPendingWrite is called with writes held. It retries only known bytes,
// never the provider call that produced them.
func (s *Service) retryPendingWrite(conv *conversation) {
	conv.mu.Lock()
	pending := conv.pendingWrite
	if pending != nil && pending.Revision <= conv.durable {
		// A newer snapshot of this turn is already on disk.
		conv.pendingWrite, conv.storageError, pending = nil, "", nil
	}
	conv.mu.Unlock()
	if pending == nil {
		return
	}
	err := s.store.save(conv.meta.ID, *pending)
	conv.mu.Lock()
	defer conv.mu.Unlock()
	if err == nil {
		conv.durable = pending.Revision
		conv.pendingWrite = nil
		conv.storageError = ""
	} else {
		conv.storageError = err.Error()
	}
}

func (s *Service) Stop(id, turnID string) (TurnReceipt, error) {
	conv, err := s.lookup(id)
	if err != nil {
		return TurnReceipt{}, err
	}
	s.ensureConversationRecovery(id)
	s.load(conv)
	s.admissions.RLock()
	if s.isClosed() {
		s.admissions.RUnlock()
		return TurnReceipt{}, &Error{Code: "closed", Detail: "conversation service is closed"}
	}
	// Serialize with the terminal commit: whichever obtains writes first wins.
	// The model call never holds this lock while waiting for inference.
	conv.writes.Lock()
	conv.mu.Lock()
	for i := range conv.turns {
		turn := &conv.turns[i]
		if turn.ID != turnID {
			continue
		}
		if conv.active == nil || conv.active.id != turnID {
			if conv.active == nil && turn.State == "running" && turn.quotaPending != nil {
				conv.revision++
				now := time.Now().UTC()
				turn.State, turn.Cause, turn.Revision, turn.FinishedAt = "interrupted", "user_stop", conv.revision, &now
				turn.ElapsedMS = elapsedTurnMS(turn.AcceptedAt, turn.FinishedAt)
				finalizeQuotaTurn(turn, "user_stop")
				saved := *turn
				conv.mu.Unlock()
				saveErr := s.store.save(id, saved)
				conv.mu.Lock()
				if saveErr != nil {
					conv.storageError, conv.pendingWrite = saveErr.Error(), &saved
				} else {
					conv.durable = saved.Revision
					if conv.pendingWrite != nil { // an error found while loading stays
						conv.storageError, conv.pendingWrite = "", nil
					}
				}
				result := receipt(id, saved, true, conv.durable)
				conv.mu.Unlock()
				conv.writes.Unlock()
				s.admissions.RUnlock()
				s.publish(Event{SessionID: id, TurnID: turnID, Revision: saved.Revision})
				if saveErr != nil {
					return result, &Error{Code: "storage", Detail: saveErr.Error()}
				}
				return result, nil
			}
			result := receipt(id, *turn, true, conv.durable)
			closeResident := conv.active == nil
			conv.mu.Unlock()
			if closeResident {
				s.closeNativeRuntime(id, turnID)
			}
			// A terminal turn can still own delegated work. Stop that exact
			// branch without touching the saved answer or a newer active turn.
			workerEvents := s.stopWorkersOwnedLocked(id, turnID)
			conv.writes.Unlock()
			s.admissions.RUnlock()
			for _, worker := range workerEvents {
				s.publishWorker(worker)
			}
			return result, nil
		}
		if !conv.live.Stopping {
			conv.active.cause = "user_stop"
			turn.Cause = "user_stop"
			conv.live.Stopping = true
			conv.revision++
			turn.Revision = conv.revision
			interruptTurnQuestions(turn, "user_stop")
			finalizeQuotaTurn(turn, "user_stop")
			conv.active.cancel()
		}
		saved := *turn
		conv.mu.Unlock()
		s.closeNativeRuntime(id, turnID)
		workerEvents := s.stopWorkersOwnedLocked(id, turnID)
		err := s.store.save(id, saved)
		conv.mu.Lock()
		if err != nil {
			conv.storageError = err.Error()
			conv.pendingWrite = &saved
		} else {
			conv.durable = saved.Revision
			conv.storageError, conv.pendingWrite = "", nil
		}
		durable := conv.durable
		conv.mu.Unlock()
		conv.writes.Unlock()
		s.admissions.RUnlock()
		s.publish(Event{SessionID: id, TurnID: turnID, Revision: saved.Revision})
		for _, worker := range workerEvents {
			s.publishWorker(worker)
		}
		result := receipt(id, saved, true, durable)
		result.State = "stopping"
		if err != nil {
			return result, &Error{Code: "storage", Detail: err.Error()}
		}
		return result, nil
	}
	conv.mu.Unlock()
	conv.writes.Unlock()
	s.admissions.RUnlock()
	return TurnReceipt{}, &Error{Code: "not_found", Detail: "turn not found"}
}

// Close prevents further durable writes and notifications before returning.
// A cancellation-ignoring provider may still exit later; its cleanup is then
// memory-only, so a replacement process cannot have its history overwritten.
func (s *Service) Close() {
	// Cancel capability probes before waiting for admissions that own this
	// context. The gate remains the durable-write barrier below.
	s.cancel()
	s.earlier.stop()
	s.ahead.stop()
	s.admissions.Lock()
	s.mu.Lock()
	first := !s.closed
	if first {
		s.closed = true
	}
	s.mu.Unlock()
	if first {
		s.memory.close()
		s.closeWorkers()
		_ = s.archive.Close()
	}
	s.admissions.Unlock()
	s.earlier.worker.Wait()
	s.ahead.worker.Wait()
	s.behind.Wait()
	s.compacting.Wait()
	s.purgeRunning.Wait()
	if s.deletionMaintenanceDone != nil {
		<-s.deletionMaintenanceDone
	}
	// No lifetime gate is held while waiting for the existing fast notifier.
	s.publications.Lock()
	s.publications.Unlock()
}
