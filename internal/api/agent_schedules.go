// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/agent/subagents"
	"github.com/quardexus/multidex/internal/securematerial"
)

const agentScheduleStoreLimit = 8 << 20
const agentScheduleTextLimit = 128 << 10

var agentScheduleID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type agentScheduleSpec struct {
	Instructions *string              `json:"instructions,omitempty"`
	ID           string               `json:"id"`
	Title        string               `json:"title,omitempty"`
	Schedule     string               `json:"schedule"`
	StartAt      string               `json:"start_at,omitempty"`
	Text         string               `json:"text"`
	Enabled      bool                 `json:"enabled"`
	Provider     string               `json:"provider,omitempty"`
	Model        string               `json:"model,omitempty"`
	Effort       string               `json:"effort,omitempty"`
	Fallback     *agent.FallbackRoute `json:"fallback,omitempty"`
}

// A pending occurrence contains the exact admitted body, including its route.
// It is persisted before admission and never reconstructed after a restart.
type agentSchedulePending struct {
	Due     time.Time         `json:"due"`
	Request agent.SendRequest `json:"request"`
}

type agentSchedule struct {
	agentScheduleSpec
	SessionID     string                `json:"session_id"`
	Generation    string                `json:"generation"`
	NextRun       time.Time             `json:"next_run"`
	Pending       *agentSchedulePending `json:"pending,omitempty"`
	LastRun       *time.Time            `json:"last_run,omitempty"`
	LastRequestID string                `json:"last_request_id,omitempty"`
	LastTurnID    string                `json:"last_turn_id,omitempty"`
	LastState     string                `json:"last_state,omitempty"`
	LastError     string                `json:"last_error,omitempty"`
	Exhausted     bool                  `json:"exhausted,omitempty"`
}

type agentSchedulePatch struct {
	Instructions *string         `json:"instructions,omitempty"`
	ID           string          `json:"id,omitempty"`
	Title        *string         `json:"title,omitempty"`
	Schedule     *string         `json:"schedule,omitempty"`
	StartAt      *string         `json:"start_at,omitempty"`
	Text         *string         `json:"text,omitempty"`
	Enabled      *bool           `json:"enabled,omitempty"`
	Provider     *string         `json:"provider,omitempty"`
	Model        *string         `json:"model,omitempty"`
	Effort       *string         `json:"effort,omitempty"`
	Fallback     json.RawMessage `json:"fallback,omitempty"`
}

func (p agentSchedulePatch) apply(spec agentScheduleSpec) (agentScheduleSpec, error) {
	if p.Instructions != nil {
		value := *p.Instructions
		spec.Instructions = &value
	}
	for _, item := range []struct {
		src *string
		dst *string
	}{
		{p.Title, &spec.Title}, {p.Schedule, &spec.Schedule}, {p.StartAt, &spec.StartAt}, {p.Text, &spec.Text},
		{p.Provider, &spec.Provider}, {p.Model, &spec.Model}, {p.Effort, &spec.Effort},
	} {
		if item.src != nil {
			*item.dst = *item.src
		}
	}
	if p.Enabled != nil {
		spec.Enabled = *p.Enabled
	}
	if len(p.Fallback) != 0 {
		var err error
		spec.Fallback, err = decodeScheduleFallback(p.Fallback)
		if err != nil {
			return spec, err
		}
	}
	return spec, nil
}

type agentSchedules struct {
	mu          sync.Mutex
	runLogsOnce sync.Once
	runLogs     *scheduleRunHistory
	runMu       sync.Mutex // one due dispatcher; never acquired by callbacks or Close
	path        string
	service     *agent.Service
	jobs        map[string]agentSchedule
	retryAt     map[string]time.Time
	wake        chan struct{}
	done        chan struct{}
	stopped     chan struct{}
	closeOnce   sync.Once
	closed      bool
	write       func(string, []byte, int64) error
}

func scheduleKey(session, id string) string   { return session + "/" + id }
func scheduleError(code, detail string) error { return &agent.Error{Code: code, Detail: detail} }

func loadAgentSchedules(path string, service *agent.Service) (*agentSchedules, error) {
	c := &agentSchedules{path: path, service: service, jobs: map[string]agentSchedule{}, retryAt: map[string]time.Time{}, wake: make(chan struct{}, 1), done: make(chan struct{}), stopped: make(chan struct{}), write: securematerial.AtomicWrite}
	raw, err := securematerial.ReadBounded(path, agentScheduleStoreLimit)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	var jobs []agentSchedule
	if err := json.Unmarshal(raw, &jobs); err != nil {
		return nil, fmt.Errorf("decode agent schedules: %w", err)
	}
	for _, job := range jobs {
		checked := job.agentScheduleSpec
		if _, err := nextSchedule(checked.Schedule, time.Now().UTC()); errors.Is(err, errNoScheduledRun) {
			checked.Schedule = "@every 1m" // runOccurrence disables the job after its saved run
		}
		if err := validateAgentSchedule(checked); err != nil {
			return nil, err
		}
		if job.SessionID == "" || job.Generation == "" || job.NextRun.IsZero() {
			return nil, fmt.Errorf("incomplete agent schedule")
		}
		if job.Exhausted && (job.Enabled || strings.TrimSpace(job.Schedule) != "" || job.LastRequestID == "" || job.Pending != nil) {
			return nil, fmt.Errorf("invalid exhausted one-time schedule")
		}
		key := scheduleKey(job.SessionID, job.ID)
		if _, exists := c.jobs[key]; exists {
			return nil, fmt.Errorf("duplicate agent schedule")
		}
		if job.Pending != nil && (job.Pending.Request.RequestID == "" || job.Pending.Due.IsZero()) {
			return nil, fmt.Errorf("incomplete pending occurrence")
		}
		c.jobs[key] = job
	}
	return c, nil
}

func openAgentSchedules(path string, service *agent.Service, installed ...func(owner string) bool) (*agentSchedules, error) {
	c, err := loadAgentSchedules(path, service)
	if err != nil {
		return nil, err
	}
	if len(installed) > 0 {
		c.disableOrphans(installed[0])
	}
	go c.loop()
	return c, nil
}

// disableOrphans switches off the schedules a removed module left behind.
func (c *agentSchedules) disableOrphans(installed func(owner string) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := false
	for key, job := range c.jobs {
		owner, err := c.service.SessionOwner(job.SessionID)
		if !job.Enabled || err != nil || owner.Kind != "app" || installed(owner.ID) {
			continue
		}
		job.Enabled, job.Pending, job.LastState = false, nil, "error"
		job.LastError = fmt.Sprintf("the application %q is not installed", namespaceApp(owner.ID))
		c.jobs[key], changed = job, true
	}
	if changed {
		if err := c.saveLocked(); err != nil {
			log.Printf("Agent scheduler: schedules of removed applications are off for this run only: %v", err)
		}
	}
}

// removeOwner deletes every schedule of the conversations of one owner.
func (c *agentSchedules) removeOwner(owner agent.AgentOwner) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := map[string]agentSchedule{}
	for key, job := range c.jobs {
		if actual, err := c.service.SessionOwner(job.SessionID); err == nil && actual == owner {
			removed[key] = job
			delete(c.jobs, key)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	if err := c.saveLocked(); err != nil {
		maps.Copy(c.jobs, removed)
		return scheduleError("storage", err.Error())
	}
	for key := range removed {
		delete(c.retryAt, key)
	}
	c.signal()
	return nil
}

func (c *agentSchedules) Close() {
	c.closeOnce.Do(func() { c.mu.Lock(); c.closed = true; close(c.done); c.mu.Unlock() })
	<-c.stopped
}

// agentSchedulePastGrace admits a start_at set to about now.
const agentSchedulePastGrace = time.Minute

// freshAgentScheduleStart refuses a start_at that this request sets or changes
// to a time already past. A model may not know the current date and can anchor
// a recurring schedule in the past, causing it to fire immediately instead of
// at the next planned slot. The refusal names the current time, so the next
// call can be right. A replayed creation and an update that keeps the saved
// start_at are not refused.
func freshAgentScheduleStart(patch agentSchedulePatch, spec agentScheduleSpec, old agentSchedule, exists bool, now time.Time) error {
	if patch.StartAt == nil || spec.StartAt == "" || exists && old.StartAt == spec.StartAt {
		return nil
	}
	start, err := agentScheduleStart(spec.StartAt)
	if err != nil || !start.Before(now.Add(-agentSchedulePastGrace)) {
		return nil
	}
	return scheduleError("invalid", fmt.Sprintf("start_at %s is in the past; it is now %s. Give the next occurrence you mean: a future date and time with its timezone",
		spec.StartAt, now.Format(time.RFC3339)))
}

func validateAgentSchedule(spec agentScheduleSpec) error {
	if !agent.ValidTaskInstructions(spec.Instructions) {
		return scheduleError("invalid", "task instructions exceed 64 KiB or are not UTF-8")
	}
	if !agentScheduleID.MatchString(spec.ID) || !utf8.ValidString(spec.Title) || len(spec.Title) > 200 || !utf8.ValidString(spec.Text) || strings.TrimSpace(spec.Text) == "" || len(spec.Text) > agentScheduleTextLimit {
		return scheduleError("invalid", "schedule requires a stable id, a bounded title and nonempty text (at most 128 KiB)")
	}
	if len(spec.Schedule) > 128 {
		return scheduleError("invalid", "schedule expression is too long")
	}
	if strings.TrimSpace(spec.Schedule) != "" {
		if _, err := nextSchedule(spec.Schedule, time.Now().UTC()); err != nil {
			return scheduleError("invalid", err.Error())
		}
	}
	if _, err := firstAgentSchedule(spec, time.Now().UTC()); err != nil {
		return scheduleError("invalid", err.Error())
	}
	for _, v := range []string{spec.Provider, spec.Model, spec.Effort} {
		if !utf8.ValidString(v) || v != strings.TrimSpace(v) || len(v) > 256 {
			return scheduleError("invalid", "invalid provider/model/effort")
		}
	}
	if len(spec.Effort) > 32 {
		return scheduleError("invalid", "effort is too long")
	}
	if spec.Provider != "" && subagents.ProviderMode(spec.Provider) == "" {
		return scheduleError("invalid", "provider must be a route id such as api:<id>, local:<id>, builtin:<id> or cli:<id>; omit it to use this conversation's provider")
	}
	return agent.ValidateFallbackRoute(spec.Fallback)
}

func (c *agentSchedules) session(id string) (agent.Snapshot, error) {
	if c.service == nil {
		return agent.Snapshot{}, scheduleError("closed", "agent service is unavailable")
	}
	view, err := c.service.Get(id, 0, 1)
	if err != nil {
		return view, err
	}
	if view.Origin == "legacy" || view.Internal != nil {
		return view, scheduleError("read_only", "schedules require a regular writable conversation")
	}
	return view, nil
}

func (c *agentSchedules) request(spec agentScheduleSpec, session string) (agent.SendRequest, error) {
	view, err := c.session(session)
	if err != nil {
		return agent.SendRequest{}, err
	}
	route := agent.SendRequest{}
	if view.Instance != nil {
		route.Provider = view.Instance.Provider
		route.Model = view.Instance.Model
		route.Effort = view.Instance.Effort
	}
	if route.Provider == "" && len(view.Turns) > 0 {
		t := view.Turns[len(view.Turns)-1]
		route.Provider = t.Provider
		route.Model = t.Model
		route.Effort = t.Effort
	}
	if spec.Provider != "" && spec.Provider != route.Provider {
		route.Provider = spec.Provider
		route.Model = ""
		route.Effort = ""
	}
	if spec.Model != "" {
		if spec.Model != route.Model {
			route.Effort = ""
		}
		route.Model = spec.Model
	}
	if spec.Effort != "" {
		route.Effort = spec.Effort
	}
	if route.Provider == "" {
		return route, scheduleError("invalid", "select a provider for this schedule or send a message with a provider in this conversation first")
	}
	if _, err := subagents.ResolveMode("", route.Provider); err != nil {
		return route, scheduleError("invalid", err.Error())
	}
	route.Text = spec.Text
	route.Instructions = spec.Instructions
	if spec.Fallback != nil {
		fallback := *spec.Fallback
		route.Fallback = &fallback
	}
	return route, nil
}

func (c *agentSchedules) list(session string) ([]agentSchedule, error) {
	if _, err := c.session(session); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	jobs := []agentSchedule{}
	for _, job := range c.jobs {
		if job.SessionID == session {
			jobs = append(jobs, job)
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })
	// Receipts are authoritative for progress after acceptance. Listing never
	// resends a message and does not need to persist a derived terminal state.
	for i := range jobs {
		if jobs[i].LastRequestID != "" {
			if r, err := c.service.FindRequest(session, jobs[i].LastRequestID); err == nil {
				jobs[i].LastState = r.State
			}
		}
	}
	return jobs, nil
}

func (c *agentSchedules) put(session, id string, patch agentSchedulePatch, create bool) (agentSchedule, bool, error) {
	if !agentScheduleID.MatchString(id) || patch.ID != "" && patch.ID != id {
		return agentSchedule{}, false, scheduleError("invalid", "a stable schedule id is required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return agentSchedule{}, false, scheduleError("closed", "scheduler is closed")
	}
	key := scheduleKey(session, id)
	old, exists := c.jobs[key]
	if !create && !exists {
		return agentSchedule{}, false, scheduleError("not_found", "schedule not found")
	}
	base := agentScheduleSpec{ID: id, Enabled: true}
	if !create {
		base = old.agentScheduleSpec
	}
	spec, err := patch.apply(base)
	if err != nil {
		return agentSchedule{}, false, err
	}
	if start, err := agentScheduleStart(spec.StartAt); err != nil {
		return agentSchedule{}, false, scheduleError("invalid", err.Error())
	} else if !start.IsZero() {
		spec.StartAt = start.Format(time.RFC3339Nano)
	}
	if err := validateAgentSchedule(spec); err != nil {
		return agentSchedule{}, false, err
	}
	if err := freshAgentScheduleStart(patch, spec, old, exists, time.Now().UTC()); err != nil {
		return agentSchedule{}, false, err
	}
	if _, err := c.request(spec, session); err != nil {
		return agentSchedule{}, false, err
	}
	if exists && create {
		replayed := spec
		if old.Exhausted {
			// Completion turns enabled off; retrying its original creation
			// must return that receipt without rearming the occurrence.
			replayed.Enabled = old.Enabled
		}
		if reflect.DeepEqual(old.agentScheduleSpec, replayed) {
			return old, false, nil
		}
		return agentSchedule{}, false, scheduleError("conflict", "schedule id already has different settings")
	}
	if exists && reflect.DeepEqual(old.agentScheduleSpec, spec) {
		return old, false, nil
	}
	timingChanged := !exists || old.Schedule != spec.Schedule || old.StartAt != spec.StartAt
	if old.Exhausted && !timingChanged && spec.Enabled {
		return agentSchedule{}, false, scheduleError("invalid", "this one-time occurrence was already admitted; choose a new start_at to schedule another run")
	}
	count := 0
	for _, j := range c.jobs {
		if j.SessionID == session {
			count++
		}
	}
	if !exists && (count >= 32 || len(c.jobs) >= 256) {
		return agentSchedule{}, false, scheduleError("invalid", "schedule limit reached (32 per conversation, 256 total)")
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return agentSchedule{}, false, err
	}
	job := old
	job.agentScheduleSpec = spec
	job.SessionID = session
	job.Generation = hex.EncodeToString(random)
	if timingChanged {
		job.NextRun, _ = firstAgentSchedule(spec, time.Now().UTC())
		job.Pending = nil
		job.Exhausted = false
	}
	if !old.Enabled && old.LastState == "error" {
		// A permanent admission rejection has no running turn to reconcile.
		// Let corrected input/routing prepare a new request on resume. Clear
		// the stale error state so a later pause cannot mistake a live claim
		// for this rejected occurrence.
		job.Pending = nil
		job.LastState = "waiting"
	}
	job.LastError = ""
	// A timing edit supersedes an occurrence. Other edits keep its exact
	// pending request so a claimed call cannot be repeated on edit or resume.
	// Its generation fence still prevents overwriting the new settings.
	// Preserve an existing durable receipt even if its scheduler write failed.
	if old.Pending != nil {
		if r, err := c.service.FindRequest(session, old.Pending.Request.RequestID); err == nil {
			if !timingChanged {
				job.Pending = old.Pending
			}
			job.LastRequestID = r.RequestID
			job.LastTurnID = r.TurnID
			job.LastState = r.State
		}
	}
	c.jobs[key] = job
	if err := c.saveLocked(); err != nil {
		if exists {
			c.jobs[key] = old
		} else {
			delete(c.jobs, key)
		}
		return agentSchedule{}, false, scheduleError("storage", err.Error())
	}
	delete(c.retryAt, key)
	c.signal()
	return job, !exists, nil
}

func (c *agentSchedules) remove(session, id string) (bool, error) {
	if _, err := c.session(session); err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false, scheduleError("closed", "scheduler is closed")
	}
	key := scheduleKey(session, id)
	old, exists := c.jobs[key]
	if !exists {
		return false, nil
	}
	delete(c.jobs, key)
	if err := c.saveLocked(); err != nil {
		c.jobs[key] = old
		return false, scheduleError("storage", err.Error())
	}
	delete(c.retryAt, key)
	c.signal()
	return true, nil
}

func (c *agentSchedules) saveLocked() error {
	jobs := make([]agentSchedule, 0, len(c.jobs))
	for _, job := range c.jobs {
		jobs = append(jobs, job)
	}
	sort.Slice(jobs, func(i, j int) bool {
		return scheduleKey(jobs[i].SessionID, jobs[i].ID) < scheduleKey(jobs[j].SessionID, jobs[j].ID)
	})
	raw, err := json.MarshalIndent(jobs, "", "  ")
	if err != nil {
		return err
	}
	return c.write(c.path, append(raw, '\n'), agentScheduleStoreLimit)
}

func (c *agentSchedules) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *agentSchedules) loop() {
	defer close(c.stopped)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-c.wake:
		case <-timer.C:
		}
		finished := make(chan struct{})
		go func() { c.runDue(time.Now().UTC()); close(finished) }()
		select {
		case <-c.done:
			// Admission may still be performing a capability probe or publishing
			// a callback. The service owns that call's context; do not delay its
			// shutdown behind this loop. Generation fences protect late results.
			return
		case <-finished:
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(c.untilNext(time.Now().UTC()))
	}
}

func (c *agentSchedules) untilNext(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	wait := time.Hour
	for key, job := range c.jobs {
		if !job.Enabled {
			continue
		}
		due := job.NextRun
		if retry := c.retryAt[key]; retry.After(due) {
			due = retry
		}
		d := due.Sub(now)
		if d < wait {
			wait = d
		}
	}
	if wait < 0 {
		return 0
	}
	return wait
}

func (c *agentSchedules) runDue(now time.Time) {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	now = now.UTC()
	c.mu.Lock()
	if c.closed || c.service == nil {
		c.mu.Unlock()
		return
	}
	keys := make([]string, 0, len(c.jobs))
	for key := range c.jobs {
		keys = append(keys, key)
	}
	c.mu.Unlock()
	sort.Strings(keys)
	for _, key := range keys {
		c.runOccurrence(key, now)
	}
}

func (c *agentSchedules) currentLocked(key string, job agentSchedule) bool {
	current, exists := c.jobs[key]
	if c.closed || !exists || !current.Enabled || current.Generation != job.Generation {
		return false
	}
	if current.Pending == nil || job.Pending == nil {
		return current.Pending == nil && job.Pending == nil
	}
	return current.Pending.Request.RequestID == job.Pending.Request.RequestID
}

func (c *agentSchedules) runOccurrence(key string, now time.Time) {
	c.mu.Lock()
	job, exists := c.jobs[key]
	ready := !c.closed && exists && job.Enabled && !job.NextRun.After(now) && !c.retryAt[key].After(now)
	c.mu.Unlock()
	if !ready {
		return
	}
	if job.Pending == nil {
		request, err := c.request(job.agentScheduleSpec, job.SessionID)
		if err != nil {
			c.recordFailure(key, job, err, now, true)
			return
		}
		digest := sha256.Sum256([]byte(key + "/" + job.Generation + "/" + job.NextRun.UTC().Format(time.RFC3339Nano)))
		request.RequestID = "schedule-" + hex.EncodeToString(digest[:16])
		prepared := job
		prepared.Pending = &agentSchedulePending{Due: job.NextRun, Request: request}
		c.mu.Lock()
		if !c.currentLocked(key, job) {
			c.mu.Unlock()
			return
		}
		c.jobs[key] = prepared
		if err := c.saveLocked(); err != nil {
			c.jobs[key] = job
			c.retryAt[key] = now.Add(5 * time.Second)
			c.mu.Unlock()
			return
		}
		job = prepared
		c.mu.Unlock()
	}
	// These service calls can load state, probe capabilities and publish
	// callbacks. None may run under the scheduler state mutex.
	receipt, err := c.service.FindRequest(job.SessionID, job.Pending.Request.RequestID)
	if err != nil || !receipt.Durable {
		var failure *agent.Error
		if err != nil && (!errors.As(err, &failure) || failure.Code != "not_found") {
			c.recordFailure(key, job, err, now, false)
			return
		}
		owner, ownerErr := c.service.SessionOwner(job.SessionID)
		if ownerErr != nil {
			c.recordFailure(key, job, ownerErr, now, true)
			return
		}
		c.mu.Lock()
		claimed := c.currentLocked(key, job)
		c.mu.Unlock()
		if !claimed {
			return
		}
		// This is the claim boundary. The exact request was durable before it.
		// Pause/delete before this point prevents admission; after it the call
		// is already authorized and may finish, without resurrecting the job.
		receipt, err = c.service.StartInstance(owner, job.SessionID, job.Pending.Request)
	}
	if err != nil {
		var failure *agent.Error
		permanent := errors.As(err, &failure) && (failure.Code == "invalid" || failure.Code == "not_found" || failure.Code == "read_only" || failure.Code == "conflict")
		c.recordFailure(key, job, err, now, permanent)
		return
	}
	if !receipt.Durable {
		c.recordFailure(key, job, scheduleError("storage", "acceptance is not durable yet"), now, false)
		return
	}
	c.logOccurrence(job, now, &receipt, nil, false)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.currentLocked(key, job) {
		return
	}
	updated := job
	updated.Pending = nil
	updated.LastRun = &now
	updated.LastRequestID, updated.LastTurnID, updated.LastState = receipt.RequestID, receipt.TurnID, receipt.State
	updated.LastError = ""
	if strings.TrimSpace(job.Schedule) == "" {
		updated.Enabled = false
		updated.Exhausted = true
	} else if next, err := followingAgentSchedule(job.agentScheduleSpec, now); err != nil {
		updated.Enabled = false
		updated.LastError = err.Error()
	} else {
		updated.NextRun = next
	}
	c.jobs[key] = updated
	if err := c.saveLocked(); err != nil {
		c.jobs[key] = job
		c.retryAt[key] = now.Add(5 * time.Second)
	} else {
		delete(c.retryAt, key)
	}
}

func (c *agentSchedules) recordFailure(key string, old agentSchedule, err error, now time.Time, permanent bool) {
	c.mu.Lock()
	current := c.currentLocked(key, old)
	if current {
		c.recordFailureLocked(key, old, err, now, permanent)
	}
	c.mu.Unlock()
	if current {
		c.logOccurrence(old, now, nil, err, permanent)
	}
}

func (c *agentSchedules) recordFailureLocked(key string, old agentSchedule, err error, now time.Time, permanent bool) {
	updated := old
	updated.LastError = err.Error()
	if len(updated.LastError) > 1024 {
		updated.LastError = updated.LastError[:1024]
	}
	updated.LastState = "waiting"
	if permanent {
		updated.Enabled = false
		updated.LastState = "error"
	}
	c.jobs[key] = updated
	if saveErr := c.saveLocked(); saveErr != nil {
		c.jobs[key] = old
	}
	c.retryAt[key] = now.Add(5 * time.Second)
}

// retireApplicationAgents ends the work the agents of an uninstalled module
// still had: schedules, waiting messages and the running turn. The dialogs stay.
func (s *Server) retireApplicationAgents(name string) error {
	if s.conversations == nil {
		return nil
	}
	owner := s.appAgentOwner(name)
	if s.agentSchedules != nil {
		if err := s.agentSchedules.removeOwner(owner); err != nil {
			return err
		}
	}
	instances, err := s.conversations.ListInstances(owner)
	if err != nil {
		return err
	}
	for _, instance := range instances {
		if queue, err := s.conversations.QueuedMessages(instance.ID); err == nil {
			for _, item := range queue.Items {
				_, _ = s.conversations.CancelQueuedMessage(instance.ID, item.RequestID)
			}
		}
		snapshot, err := s.conversations.Get(instance.ID, 0, 1)
		if err != nil || len(snapshot.Turns) == 0 {
			continue
		}
		if turn := snapshot.Turns[len(snapshot.Turns)-1]; turn.State == "running" {
			if _, err := s.conversations.Stop(instance.ID, turn.ID); err != nil {
				log.Printf("Uninstall %s: its agent could not be stopped: %v", name, err)
			}
		}
	}
	return nil
}

func (s *Server) applicationInstalled(name string) bool {
	if s.dexus != nil {
		if _, err := s.dexus.GetModuleConfig(name); err == nil {
			return true
		}
	}
	_, err := os.Lstat(filepath.Join(s.installedAppsDir(), name))
	return !errors.Is(err, os.ErrNotExist)
}

func (s *Server) scheduleService(w http.ResponseWriter, r *http.Request) (*agentSchedules, bool) {
	if s.agentSchedules == nil {
		jsonErr(w, "agent scheduler is unavailable", http.StatusServiceUnavailable)
		return nil, false
	}
	// Instance routes additionally enforce their app-owner boundary in the
	// common wrapper. Administrative session routes can manage any session.
	if _, err := s.agentSchedules.session(r.PathValue("id")); err != nil {
		conversationError(w, err)
		return nil, false
	}
	return s.agentSchedules, true
}

func (s *Server) handleAgentScheduleList(w http.ResponseWriter, r *http.Request) {
	c, ok := s.scheduleService(w, r)
	if !ok {
		return
	}
	jobs, err := c.list(r.PathValue("id"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, map[string]any{"schedules": jobs, "timezone": "UTC"})
}
func (s *Server) handleAgentScheduleCreate(w http.ResponseWriter, r *http.Request) {
	s.handleAgentSchedulePut(w, r, true)
}
func (s *Server) handleAgentScheduleUpdate(w http.ResponseWriter, r *http.Request) {
	s.handleAgentSchedulePut(w, r, false)
}
func (s *Server) handleAgentSchedulePut(w http.ResponseWriter, r *http.Request, create bool) {
	c, ok := s.scheduleService(w, r)
	if !ok {
		return
	}
	var patch agentSchedulePatch
	if err := decodeStrictJSONBody(w, r, 256<<10, &patch); err != nil {
		jsonErr(w, err.Error(), http.StatusBadRequest)
		return
	}
	id := r.PathValue("schedule")
	if create {
		id = patch.ID
	}
	job, created, err := c.put(r.PathValue("id"), id, patch, create)
	if err != nil {
		conversationError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	jsonStatus(w, status, job)
}
func (s *Server) handleAgentScheduleDelete(w http.ResponseWriter, r *http.Request) {
	c, ok := s.scheduleService(w, r)
	if !ok {
		return
	}
	removed, err := c.remove(r.PathValue("id"), r.PathValue("schedule"))
	if err != nil {
		conversationError(w, err)
		return
	}
	jsonOK(w, map[string]any{"removed": removed})
}

// CallAgentScheduleTool is the host-side adapter used by the common agent tool
// dispatcher. SessionID is trusted scope, never an argument supplied by a model.
func (s *Server) CallAgentScheduleTool(ctx context.Context, sessionID, name string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.agentSchedules == nil {
		return nil, scheduleError("closed", "agent scheduler is unavailable")
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	if len(raw) > 256<<10 {
		return nil, scheduleError("invalid", "schedule input is too large")
	}
	decode := func(out any) error {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(out); err != nil {
			return scheduleError("invalid", err.Error())
		}
		if err := d.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return scheduleError("invalid", "expected one object")
		}
		return nil
	}
	switch strings.TrimPrefix(name, "schedules.") {
	case "list":
		if err := decode(&struct{}{}); err != nil {
			return nil, err
		}
		jobs, err := s.agentSchedules.list(sessionID)
		views := make([]map[string]any, 0, len(jobs))
		for _, job := range jobs {
			views = append(views, agentScheduleToolView(job))
		}
		return map[string]any{"schedules": views, "timezone": "UTC"}, err
	case "put":
		var patch agentSchedulePatch
		if err := decode(&patch); err != nil {
			return nil, err
		}
		if patch.ID == "" {
			return nil, scheduleError("invalid", "stable id is required")
		}
		// Tool put is a true idempotent upsert; HTTP creation remains a strict
		// create-or-replay contract and HTTP PUT remains update-only.
		job, _, err := s.agentSchedules.put(sessionID, patch.ID, patch, false)
		var failure *agent.Error
		if errors.As(err, &failure) && failure.Code == "not_found" {
			job, _, err = s.agentSchedules.put(sessionID, patch.ID, patch, true)
		}
		return agentScheduleToolView(job), err
	case "remove":
		var body struct {
			ID string `json:"id"`
		}
		if err := decode(&body); err != nil {
			return nil, err
		}
		removed, err := s.agentSchedules.remove(sessionID, body.ID)
		return map[string]any{"removed": removed}, err
	default:
		return nil, scheduleError("invalid", "unknown schedule tool")
	}
}

func agentScheduleToolView(job agentSchedule) map[string]any {
	text := []rune(job.Text)
	truncated := len(text) > 512
	if truncated {
		text = text[:512]
	}
	return map[string]any{"id": job.ID, "title": job.Title, "schedule": job.Schedule, "start_at": job.StartAt, "enabled": job.Enabled, "exhausted": job.Exhausted, "text": string(text), "text_truncated": truncated, "provider": job.Provider, "model": job.Model, "effort": job.Effort, "fallback": job.Fallback, "next_run": job.NextRun, "last_run": job.LastRun, "last_request_id": job.LastRequestID, "last_turn_id": job.LastTurnID, "last_state": job.LastState, "last_error": job.LastError, "pending": job.Pending != nil}
}

func (s *Server) agentScheduleTool(ctx context.Context, scope agent.CallScope, name string, args map[string]any, contract json.RawMessage, commit func(agent.ToolIntent) error) agent.ToolReceipt {
	raw, err := json.Marshal(args)
	if err != nil {
		return agentToolFailure("invalid_args", err.Error())
	}
	id := "local:" + scope.TurnID + ":" + scope.StepID
	if err := commit(agent.ToolIntent{CallID: id, Capability: name, Args: raw, Contract: contract}); err != nil {
		return agentToolFailure("journal_failed", err.Error())
	}
	result, err := s.CallAgentScheduleTool(ctx, scope.SessionID, name, args)
	var receipt agent.ToolReceipt
	if err != nil {
		code := "schedule_failed"
		var failure *agent.Error
		if errors.As(err, &failure) {
			code = failure.Code
		}
		receipt = agentToolFailure(code, err.Error())
	} else {
		receipt = agentToolResult(result)
	}
	receipt.CallID = id
	return receipt
}
