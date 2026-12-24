// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/appcontract"
	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	cronMinInterval      = time.Minute
	cronMaxJobsPerModule = 32
)

type cronJob struct {
	ID        string                 `json:"id"`
	Owner     string                 `json:"owner"`
	Schedule  string                 `json:"schedule"`
	To        string                 `json:"to"`
	Tool      string                 `json:"tool"`
	Args      map[string]interface{} `json:"args"`
	Enabled   bool                   `json:"enabled"`
	NextRun   time.Time              `json:"next_run"`
	LastRun   time.Time              `json:"last_run,omitempty"`
	LastOK    bool                   `json:"last_ok,omitempty"`
	LastError string                 `json:"last_error,omitempty"`
}

// key tells the schedules of different modules apart: an ID is unique only
// within its owner.
func (j cronJob) key() string { return scheduleKey(j.Owner, j.ID) }

func (j cronJob) sameWork(other cronJob) bool {
	left, _ := json.Marshal(j.Args)
	right, _ := json.Marshal(other.Args)
	return j.Owner == other.Owner && j.Schedule == other.Schedule && j.To == other.To && j.Tool == other.Tool &&
		j.Enabled == other.Enabled && bytes.Equal(left, right)
}

type moduleCron struct {
	mu          sync.Mutex
	runLogsOnce sync.Once
	runLogs     *scheduleRunHistory
	path        string
	jobs        map[string]cronJob
	server      *Server
	wake        chan struct{}
	done        chan struct{}
	closeOnce   sync.Once
	// Lifecycle and port probes can be supplied by an in-process transport.
	// nil uses the server's verified lifecycle and native dial probe.
	ensureRunning func(ctx context.Context, app string) error
	// pollInterval is the readiness poll period; zero means 50 ms.
	reachable    func(ctx context.Context, app string) error
	pollInterval time.Duration
}

func cronDeclaration() *appcontract.Declaration {
	object := map[string]interface{}{"type": "object"}
	return &appcontract.Declaration{Version: "1.0", Transport: "http", HTTPBase: "platform/cron", Tools: []appcontract.Tool{
		{Name: "list", Title: "List module schedules", Description: "Lists persistent schedules owned by the calling module.", Input: map[string]interface{}{"type": "object", "additionalProperties": false}, Output: object, SideEffects: "read", TimeoutMS: 10000, Transport: "http"},
		{Name: "put", Title: "Create or update a schedule", Description: "Creates or replaces a persistent module-owned schedule. Use a five-field cron expression or @every duration; Multidex owns the timer and invokes the declared MDX capability.", Input: map[string]interface{}{
			"type": "object", "properties": map[string]interface{}{
				"id": map[string]interface{}{"type": "string"}, "schedule": map[string]interface{}{"type": "string"},
				"to": map[string]interface{}{"type": "string"}, "tool": map[string]interface{}{"type": "string"},
				"args": map[string]interface{}{"type": "object"}, "enabled": map[string]interface{}{"type": "boolean", "default": true},
			}, "required": []interface{}{"schedule", "to", "tool", "args"}, "additionalProperties": false,
		}, Output: object, SideEffects: "write", RequireGrant: true, Idempotent: true, TimeoutMS: 10000, Transport: "http"},
		{Name: "remove", Title: "Remove a schedule", Description: "Removes one schedule owned by the calling module.", Input: map[string]interface{}{"type": "object", "properties": map[string]interface{}{"id": map[string]interface{}{"type": "string"}}, "required": []interface{}{"id"}, "additionalProperties": false}, Output: object, SideEffects: "write", RequireGrant: true, Idempotent: true, TimeoutMS: 10000, Transport: "http"},
	}}
}

func openModuleCron(path string, server *Server) (*moduleCron, error) {
	c := &moduleCron{path: path, server: server, jobs: map[string]cronJob{}, wake: make(chan struct{}, 1), done: make(chan struct{})}
	if raw, err := os.ReadFile(path); err == nil {
		var jobs []cronJob
		if err := json.Unmarshal(raw, &jobs); err != nil {
			return nil, fmt.Errorf("decode schedules: %w", err)
		}
		for _, job := range jobs {
			if job.ID != "" && job.Owner != "" {
				c.jobs[job.key()] = job
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	go c.loop()
	return c, nil
}

func (c *moduleCron) Close() { c.closeOnce.Do(func() { close(c.done) }) }

func (c *moduleCron) RemoveOwner(owner string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	removed := map[string]cronJob{}
	for key, job := range c.jobs {
		if job.Owner == owner {
			removed[key] = job
			delete(c.jobs, key)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	if err := c.saveLocked(); err != nil {
		maps.Copy(c.jobs, removed) // a repeated removal must save again
		return err
	}
	return nil
}

func (s *Server) callCronTool(_ context.Context, principal, tool string, args map[string]interface{}) appbus.CallResponse {
	owner := strings.TrimPrefix(principal, "app:")
	if owner == principal || !moduleNameRe.MatchString(owner) || s.cron == nil {
		return cronFailure("denied", "cron is available only to an installed module")
	}
	switch tool {
	case "list":
		return appbus.CallResponse{OK: true, Result: map[string]interface{}{"jobs": s.cron.list(owner)}}
	case "put":
		to, _ := args["to"].(string)
		capability, _ := args["tool"].(string)
		if to == "cron" || !moduleNameRe.MatchString(to) {
			return cronFailure("invalid_args", "scheduled target is invalid")
		}
		if s.appRegistry == nil || to != owner && !s.appRegistry.AllowedByDeclaration(owner, to, capability) {
			return cronFailure("not_granted", "scheduled capability must be declared in manifest api.uses")
		}
		if _, ok := s.appRegistry.Capability(to, capability); !ok {
			return cronFailure("unknown_tool", "scheduled capability is not registered")
		}
		job, err := s.cron.put(owner, args)
		if err != nil {
			return cronFailure("invalid_args", err.Error())
		}
		return appbus.CallResponse{OK: true, Result: job}
	case "remove":
		id, _ := args["id"].(string)
		removed, err := s.cron.remove(owner, id)
		if err != nil {
			return cronFailure("storage_error", err.Error())
		}
		return appbus.CallResponse{OK: true, Result: map[string]interface{}{"removed": removed}}
	default:
		return cronFailure("unknown_tool", "unknown cron tool")
	}
}

func cronFailure(code, message string) appbus.CallResponse {
	return appbus.CallResponse{Error: &appbus.CallError{Code: code, Message: message, Hint: "declare cron and the scheduled target in manifest api.uses"}}
}

func (c *moduleCron) list(owner string) []cronJob {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []cronJob{}
	for _, job := range c.jobs {
		if job.Owner == owner {
			out = append(out, job)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (c *moduleCron) put(owner string, args map[string]interface{}) (cronJob, error) {
	schedule, _ := args["schedule"].(string)
	next, err := nextSchedule(schedule, time.Now())
	if err != nil {
		return cronJob{}, err
	}
	id, _ := args["id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		raw := make([]byte, 12)
		if _, err := rand.Read(raw); err != nil {
			return cronJob{}, err
		}
		id = base64.RawURLEncoding.EncodeToString(raw)
	}
	to, _ := args["to"].(string)
	tool, _ := args["tool"].(string)
	payload, _ := args["args"].(map[string]interface{})
	enabled, _ := args["enabled"].(bool)
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, j := range c.jobs {
		if j.Owner == owner {
			count++
		}
	}
	job := cronJob{ID: id, Owner: owner, Schedule: schedule, To: to, Tool: tool, Args: payload, Enabled: enabled, NextRun: next}
	old, exists := c.jobs[job.key()]
	if !exists && count >= cronMaxJobsPerModule {
		return cronJob{}, fmt.Errorf("at most %d schedules are allowed", cronMaxJobsPerModule)
	}
	if exists {
		job.LastRun = old.LastRun
		job.LastOK = old.LastOK
		job.LastError = old.LastError
		if job.sameWork(old) {
			job.NextRun = old.NextRun // a module that registers its schedule at every start must not postpone it
		}
	}
	c.jobs[job.key()] = job
	if err := c.saveLocked(); err != nil {
		if exists {
			c.jobs[job.key()] = old
		} else {
			delete(c.jobs, job.key())
		}
		return cronJob{}, err
	}
	c.signal()
	return job, nil
}

func (c *moduleCron) remove(owner, id string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := scheduleKey(owner, id)
	job, ok := c.jobs[key]
	if !ok {
		return false, nil
	}
	delete(c.jobs, key)
	if err := c.saveLocked(); err != nil {
		c.jobs[key] = job
		return false, err
	}
	c.signal()
	return true, nil
}

func (c *moduleCron) saveLocked() error {
	jobs := make([]cronJob, 0, len(c.jobs))
	for _, job := range c.jobs {
		jobs = append(jobs, job)
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].key() < jobs[j].key() })
	raw, err := json.MarshalIndent(jobs, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(c.path, append(raw, '\n'), 1<<20)
}

func (c *moduleCron) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *moduleCron) loop() {
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-c.wake:
		case now := <-timer.C:
			c.runDue(now)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(c.untilNext())
	}
}

func (c *moduleCron) untilNext() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	wait := time.Hour
	for _, j := range c.jobs {
		if j.Enabled {
			d := time.Until(j.NextRun)
			if d < wait {
				wait = d
			}
		}
	}
	if wait < 0 {
		return 0
	}
	if wait > time.Hour {
		return time.Hour
	}
	return wait
}

func (c *moduleCron) runDue(now time.Time) {
	c.mu.Lock()
	due := []cronJob{}
	for key, j := range c.jobs {
		if j.Enabled && !j.NextRun.After(now) {
			tick := j
			if next, err := nextSchedule(j.Schedule, now); err == nil {
				j.NextRun = next
			} else {
				j.Enabled, j.LastError = false, err.Error()
				tick.Enabled = false // this last run belongs to the disabled job
			}
			c.jobs[key] = j
			due = append(due, tick)
		}
	}
	_ = c.saveLocked()
	c.mu.Unlock()
	for _, job := range due {
		go c.execute(job)
	}
}

func (c *moduleCron) execute(job cronJob) {
	if c.server == nil || c.server.appBus == nil {
		return
	}
	run := moduleRun(job, time.Now().UTC())
	c.runHistory().upsert(run, true)
	var ctx context.Context
	var cancel context.CancelFunc
	if job.To == "providers" && (job.Tool == "agent" || job.Tool == "infer") && c.server.appRegistry.IsVirtual(job.To) {
		// The trusted provider routes already own explicit caller/model limits.
		// A silent scheduled prefill must not inherit an unrelated cron hour cap.
		ctx, cancel = context.WithCancel(context.Background())
	} else {
		ctx, cancel = context.WithTimeout(context.Background(), time.Hour)
	}
	defer cancel()
	go func() {
		select {
		case <-c.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	response := c.dispatch(ctx, job)
	finishModuleRun(c, run, response)
	lastError := ""
	if response.Error != nil {
		lastError = response.Error.Code + ": " + response.Error.Message
	}
	c.record(job, response.OK, lastError)
}

func (c *moduleCron) dispatch(ctx context.Context, job cronJob) appbus.CallResponse {
	if response := c.checkDispatch(ctx, job); response.Error != nil {
		return response
	}
	// Check the ordinary app policy before starting executable code. This
	// preflight consumes no rate unit; the one Bus.Call below authorizes again.
	if denied := c.server.appBus.AuthorizeAppTool(job.Owner, job.To, job.Tool); denied != nil {
		return appbus.CallResponse{Error: denied}
	}
	view, exists := c.server.appRegistry.Capability(job.To, job.Tool)
	if exists && view.Kind == "tool" && !c.server.appRegistry.IsVirtual(job.To) {
		ensureRunning := c.ensureRunning
		if ensureRunning == nil {
			ensureRunning = c.server.ensureModuleRunningContext
		}
		if err := ensureRunning(ctx, job.To); err != nil {
			return cronFailure("start_failed", err.Error())
		}
		if view.Tool.Transport == "frame" {
			c.server.refreshScheduledFrame(job.To)
		}
		// Running is not an API receipt. Always wait for the native listener or
		// the exact current frame handler, including an already-starting target.
		// A running frontend is loaded by the shell's existing background-frame
		// lifecycle, without opening a tab or changing the user's selection.
		readyCtx, readyCancel := context.WithTimeout(ctx, 30*time.Second)
		err := c.waitTargetReady(readyCtx, job.To, job.Tool)
		readyCancel()
		if err != nil {
			// A native process that ended while starting failed to start; it
			// was not merely slow. Only the host's exit error is recorded.
			var exit *moduleStartExit
			if errors.As(err, &exit) {
				return cronFailure("start_failed", err.Error())
			}
			return cronFailure("start_not_ready", err.Error())
		}
	}
	if response := c.checkDispatch(ctx, job); response.Error != nil {
		return response
	}
	var rejected appbus.CallResponse
	response := c.server.appBus.Call(ctx, "app:"+job.Owner, appbus.CallRequest{
		To: job.To, Tool: job.Tool, Args: job.Args,
		Meta: appbus.CallMeta{DedupKey: fmt.Sprintf("cron-%s-%d", job.ID, job.NextRun.Unix())},
		BeforeDispatch: func(appbus.DispatchIntent) error {
			rejected = c.checkDispatch(ctx, job)
			if rejected.Error != nil {
				return fmt.Errorf("%s: %s", rejected.Error.Code, rejected.Error.Message)
			}
			return nil
		},
		BeforeExecute: func() *appbus.CallError {
			return c.checkDispatch(ctx, job).Error
		},
	})
	if rejected.Error != nil && !response.MayHaveExecuted {
		response.Error = rejected.Error
	}
	return response
}

func (c *moduleCron) checkDispatch(ctx context.Context, job cronJob) appbus.CallResponse {
	if err := ctx.Err(); err != nil {
		return cronFailure("cancelled", err.Error())
	}
	select {
	case <-c.done:
		return cronFailure("cancelled", "scheduler closed")
	default:
	}
	// A schedule removed, disabled or redefined during startup must not admit
	// an old tick. Once the bus call starts it keeps its normal in-flight rules.
	c.mu.Lock()
	current := c.currentJobLocked(job)
	c.mu.Unlock()
	if !current {
		return cronFailure("schedule_changed", "schedule was removed, disabled or redefined before dispatch")
	}
	return appbus.CallResponse{}
}

func (c *moduleCron) currentJobLocked(job cronJob) bool {
	current, exists := c.jobs[job.key()]
	return exists && current.sameWork(job)
}

// refreshScheduledFrame asks the existing shell lifecycle to reconcile this
// actual module status. A user can close a frame while its module remains
// running, so the ordinary change-only status poll has no transition to emit.
// Reconciliation reuses an existing frame and never promotes it to a tab.
// The explicit request also mounts an absent frame immediately: short tool
// deadlines can expire before the delayed stalled-frame reload watchdog.
func (s *Server) refreshScheduledFrame(app string) {
	if s.dexus == nil || s.bus == nil {
		return
	}
	for _, module := range s.dexus.ListModules() {
		if module.Name != app {
			continue
		}
		payload := map[string]interface{}{"name": module.Name, "status": module.Status, "port": module.Port, "frame_requested": true}
		if module.StartTime != nil {
			payload["start_time"] = module.StartTime.UTC().Format(time.RFC3339Nano)
		}
		s.bus.Publish("module_status_changed", payload)
		return
	}
}

// waitTargetReady blocks until this tick's target can actually take the call.
// Native registry availability can flip to "running" as soon as the module
// process is spawned, before it binds its port; dispatching at that moment
// dials an unbound loopback port and fails as transport_error in 0 ms (P07
// cold start). The wait therefore also requires one successful connection to
// the native port. Nothing is dispatched here, so waiting longer never repeats
// a write; the caller's deadline turns a port that never opens into the
// distinguishable start_not_ready outcome.
func (c *moduleCron) waitTargetReady(ctx context.Context, app, tool string) error {
	return c.server.waitModuleTargetReady(ctx, app, tool, moduleReadinessOptions{
		done: c.done, closedMessage: "scheduler closed",
		missingMessage: "scheduled capability is no longer registered",
		pollInterval:   c.pollInterval, reachable: c.reachable,
	})
}

func (c *moduleCron) record(job cronJob, success bool, lastError string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.jobs[job.key()]
	if !c.currentJobLocked(job) {
		return
	}
	current.LastRun = time.Now()
	current.LastOK = success
	if current.Enabled || lastError != "" { // a disabled job keeps the reason it stopped
		current.LastError = lastError
	}
	c.jobs[job.key()] = current
	_ = c.saveLocked()
}

var errNoScheduledRun = errors.New("schedule has no occurrence within one year")

// nextSchedule accepts @every 15m and ordinary five-field cron expressions.
// The bounded minute scan keeps the parser dependency-free and deterministic.
func nextSchedule(spec string, after time.Time) (time.Time, error) {
	spec = strings.TrimSpace(spec)
	if strings.HasPrefix(spec, "@every ") {
		d, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(spec, "@every ")))
		if err != nil || d < cronMinInterval {
			return time.Time{}, fmt.Errorf("@every duration must be at least 1m")
		}
		return after.Add(d), nil
	}
	parts := strings.Fields(spec)
	if len(parts) != 5 {
		return time.Time{}, fmt.Errorf("schedule must be five-field cron or @every duration")
	}
	sets := make([]map[int]bool, 5)
	ranges := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}}
	for i := range parts {
		set, err := parseCronField(parts[i], ranges[i][0], ranges[i][1])
		if err != nil {
			return time.Time{}, fmt.Errorf("cron field %d: %w", i+1, err)
		}
		sets[i] = set
	}
	candidate := after.Truncate(time.Minute).Add(time.Minute)
	limit := candidate.Add(366 * 24 * time.Hour)
	for candidate.Before(limit) {
		if sets[0][candidate.Minute()] && sets[1][candidate.Hour()] && sets[2][candidate.Day()] && sets[3][int(candidate.Month())] && sets[4][int(candidate.Weekday())] {
			return candidate, nil
		}
		candidate = candidate.Add(time.Minute)
	}
	return time.Time{}, errNoScheduledRun
}

func parseCronField(raw string, min, max int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, item := range strings.Split(raw, ",") {
		step := 1
		base := item
		if strings.Contains(item, "/") {
			var stepText string
			base, stepText, _ = strings.Cut(item, "/")
			if _, err := fmt.Sscanf(stepText, "%d", &step); err != nil || step < 1 {
				return nil, fmt.Errorf("invalid step")
			}
		}
		lo, hi := min, max
		if base != "*" {
			if strings.Contains(base, "-") {
				if _, err := fmt.Sscanf(base, "%d-%d", &lo, &hi); err != nil {
					return nil, fmt.Errorf("invalid range")
				}
			} else {
				if _, err := fmt.Sscanf(base, "%d", &lo); err != nil {
					return nil, fmt.Errorf("invalid value")
				}
				hi = lo
			}
		}
		if lo < min || hi > max || lo > hi {
			return nil, fmt.Errorf("value outside %d-%d", min, max)
		}
		for n := lo; n <= hi; n += step {
			out[n] = true
		}
	}
	return out, nil
}
