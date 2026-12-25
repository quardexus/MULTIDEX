// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/securematerial"
)

const scheduleRunsPerJob = 50
const scheduleRunsTotal = 500
const scheduleRunsBytes = 8 << 20
const scheduleRunPayloadBytes = 16 << 10

// Strings are display data, never HTML. JSON payloads are formatted once and
// clipped with an explicit flag; a clipped JSON preview is not executable JSON.
type scheduleRun struct {
	ID                 string     `json:"id"`
	Sequence           uint64     `json:"sequence,omitempty"`
	Kind               string     `json:"kind"`
	ScheduleID         string     `json:"schedule_id"`
	SessionID          string     `json:"session_id,omitempty"`
	Owner              string     `json:"owner,omitempty"`
	StartedAt          *time.Time `json:"started_at,omitempty"`
	FinishedAt         *time.Time `json:"finished_at,omitempty"`
	LastAttemptAt      *time.Time `json:"last_attempt_at,omitempty"`
	State              string     `json:"state"`
	Request            string     `json:"request,omitempty"`
	Response           string     `json:"response,omitempty"`
	Error              string     `json:"error,omitempty"`
	RequestFormat      string     `json:"request_format,omitempty"`
	ResponseFormat     string     `json:"response_format,omitempty"`
	TruncatedFields    []string   `json:"truncated_fields,omitempty"`
	RequestID          string     `json:"request_id,omitempty"`
	TurnID             string     `json:"turn_id,omitempty"`
	Attempts           int        `json:"attempts,omitempty"`
	Source             string     `json:"source"`
	PayloadUnavailable bool       `json:"payload_unavailable,omitempty"`
}

func (r scheduleRun) scope() string {
	return r.Kind + "/" + r.Owner + "/" + r.SessionID + "/" + r.ScheduleID
}
func (r scheduleRun) key() string { return r.scope() + "/" + r.ID }
func (r scheduleRun) timestamp() time.Time {
	if r.LastAttemptAt != nil {
		return *r.LastAttemptAt
	}
	if r.StartedAt != nil {
		return *r.StartedAt
	}
	if r.FinishedAt != nil {
		return *r.FinishedAt
	}
	return time.Time{}
}
func (r *scheduleRun) truncated(field string) {
	for _, old := range r.TruncatedFields {
		if old == field {
			return
		}
	}
	r.TruncatedFields = append(r.TruncatedFields, field)
}
func runText(value string, limit int) (string, bool) {
	value = strings.ToValidUTF8(value, "�")
	if len(value) <= limit {
		return value, false
	}
	end := limit
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end], true
}
func (r *scheduleRun) bound() {
	for _, field := range []struct {
		name  string
		value *string
		limit int
	}{
		{"request", &r.Request, scheduleRunPayloadBytes}, {"response", &r.Response, scheduleRunPayloadBytes}, {"error", &r.Error, 4096},
	} {
		var clipped bool
		*field.value, clipped = runText(*field.value, field.limit)
		if clipped {
			r.truncated(field.name)
		}
	}
}
func runJSON(value any) string {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "[Payload unavailable: cannot encode JSON]"
	}
	return string(raw)
}

// This observational journal is independent from scheduler definitions and
// durable admission. A full disk or damaged log must never prevent a run.
type scheduleRunHistory struct {
	mu           sync.Mutex
	path         string
	runs         []scheduleRun
	nextSequence uint64
	warning      string
	loadFailed   bool
	write        func(string, []byte, int64) error
}

func openScheduleRunHistory(definitionPath string) *scheduleRunHistory {
	h := &scheduleRunHistory{runs: []scheduleRun{}, write: securematerial.AtomicWrite}
	if definitionPath == "" {
		return h
	}
	h.path = strings.TrimSuffix(definitionPath, filepath.Ext(definitionPath)) + "-runs.json"
	raw, err := securematerial.ReadBounded(h.path, scheduleRunsBytes)
	if os.IsNotExist(err) {
		return h
	}
	if err == nil {
		err = json.Unmarshal(raw, &h.runs)
	}
	if err != nil {
		h.runs = []scheduleRun{}
		h.warning = "Saved run history is unavailable: " + err.Error()
		h.loadFailed = true // Preserve the damaged file instead of overwriting evidence.
	}
	for i := range h.runs {
		h.runs[i].bound()
		if h.runs[i].Kind == "module_cron" && h.runs[i].State == "running" && h.runs[i].FinishedAt == nil {
			h.runs[i].State = "unknown"
			h.runs[i].Error = "The host restarted before a final result was recorded; the outcome is unknown."
		}
	}
	h.restoreSequencesLocked()
	h.trimLocked()
	return h
}
func (h *scheduleRunHistory) trimLocked() {
	sort.Slice(h.runs, func(i, j int) bool { return h.runs[i].Sequence > h.runs[j].Sequence })
	counts := map[string]int{}
	kept := h.runs[:0]
	for _, run := range h.runs {
		key := run.scope()
		if counts[key] >= scheduleRunsPerJob || len(kept) >= scheduleRunsTotal {
			continue
		}
		counts[key]++
		kept = append(kept, run)
	}
	h.runs = kept
}
func (h *scheduleRunHistory) upsert(run scheduleRun, attempt bool) {
	h.upsertMany([]scheduleRun{run}, attempt)
}
func (h *scheduleRunHistory) upsertMany(runs []scheduleRun, attempt bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	changed := false
	for _, run := range runs {
		run.bound()
		changed = h.mergeLocked(run, attempt) || changed
	}
	if !changed && h.warning == "" {
		return
	}
	h.trimLocked()
	if h.path == "" || h.loadFailed {
		return
	}
	var raw []byte
	for {
		raw, _ = json.MarshalIndent(h.runs, "", "  ")
		if len(raw)+1 <= scheduleRunsBytes || len(h.runs) == 0 {
			break
		}
		h.runs = h.runs[:len(h.runs)-1]
	}
	if err := h.write(h.path, append(raw, '\n'), scheduleRunsBytes); err != nil {
		h.warning = "Run history could not be saved: " + err.Error()
	} else {
		h.warning = ""
	}
}
func (h *scheduleRunHistory) mergeLocked(run scheduleRun, attempt bool) bool {
	found := false
	for i, old := range h.runs {
		if old.key() != run.key() {
			continue
		}
		run.Sequence = old.Sequence
		if run.StartedAt == nil || attempt && old.StartedAt != nil {
			run.StartedAt = old.StartedAt
		}
		if run.Attempts == 0 {
			run.Attempts = old.Attempts
		}
		if attempt {
			run.Attempts++
		}
		if reflect.DeepEqual(old, run) {
			return false
		}
		h.runs[i] = run
		found = true
		break
	}
	if !found {
		h.nextSequence++
		run.Sequence = h.nextSequence
		if attempt && run.Attempts == 0 {
			run.Attempts = 1
		}
		h.runs = append(h.runs, run)
	}
	return true
}
func (h *scheduleRunHistory) list(kind, id, session, owner string) ([]scheduleRun, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	runs := []scheduleRun{}
	for _, run := range h.runs {
		if run.Kind == kind && run.ScheduleID == id && run.SessionID == session && run.Owner == owner {
			run.TruncatedFields = append([]string(nil), run.TruncatedFields...)
			runs = append(runs, run)
		}
	}
	return runs, h.warning
}
func (c *moduleCron) runHistory() *scheduleRunHistory {
	c.runLogsOnce.Do(func() { c.runLogs = openScheduleRunHistory(c.path) })
	return c.runLogs
}
func (c *agentSchedules) runHistory() *scheduleRunHistory {
	c.runLogsOnce.Do(func() { c.runLogs = openScheduleRunHistory(c.path) })
	return c.runLogs
}
func agentOccurrenceID(job agentSchedule) string {
	if job.Pending != nil {
		return job.Pending.Request.RequestID
	}
	digest := sha256.Sum256([]byte(scheduleKey(job.SessionID, job.ID) + "/" + job.Generation + "/" + job.NextRun.UTC().Format(time.RFC3339Nano)))
	return "schedule-" + hex.EncodeToString(digest[:16])
}
func (c *agentSchedules) logOccurrence(job agentSchedule, now time.Time, receipt *agent.TurnReceipt, failure error, permanent bool) {
	id := agentOccurrenceID(job)
	run := scheduleRun{ID: id, Kind: "agent", ScheduleID: job.ID, SessionID: job.SessionID, RequestID: id,
		LastAttemptAt: &now, Source: "recorded", State: "waiting", RequestFormat: "json"}
	if job.Pending != nil {
		run.Request = runJSON(job.Pending.Request)
	} else {
		run.Request = runJSON(job.agentScheduleSpec)
	}
	if failure != nil {
		run.Error = failure.Error()
		if permanent {
			run.State = "error"
			run.FinishedAt = &now
		}
	}
	if receipt != nil {
		run.StartedAt = &now
		run.State = receipt.State
		run.TurnID = receipt.TurnID
		run.RequestID = receipt.RequestID
	}
	c.runHistory().upsert(run, true)
}
func moduleRun(job cronJob, now time.Time) scheduleRun {
	digest := sha256.Sum256([]byte(job.Owner + "/" + job.ID + "/" + job.NextRun.UTC().Format(time.RFC3339Nano)))
	return scheduleRun{ID: hex.EncodeToString(digest[:16]), Kind: "module_cron", ScheduleID: job.ID, Owner: job.Owner,
		StartedAt: &now, LastAttemptAt: &now, State: "running", Source: "recorded", RequestFormat: "json",
		Request: runJSON(appbus.CallRequest{To: job.To, Tool: job.Tool, Args: job.Args})}
}
func finishModuleRun(c *moduleCron, run scheduleRun, response appbus.CallResponse) {
	now := time.Now().UTC()
	run.FinishedAt = &now
	run.ResponseFormat = "json"
	run.Response = runJSON(response)
	run.State = "failed"
	if response.OK {
		run.State = "completed"
	}
	if response.Error != nil {
		run.Error = response.Error.Code + ": " + response.Error.Message
	}
	c.runHistory().upsert(run, false)
}

type scheduleSelection struct {
	kind, id, session, owner string
	agent                    *agentSchedule
	module                   *cronJob
}

func (s *Server) selectSchedule(r *http.Request) (scheduleSelection, int, string) {
	q := r.URL.Query()
	selection := scheduleSelection{kind: q.Get("kind"), id: q.Get("id"), session: q.Get("session_id"), owner: q.Get("owner")}
	if selection.id == "" || len(selection.id) > 256 {
		return selection, 400, "a schedule id is required"
	}
	switch selection.kind {
	case "agent":
		if !agentScheduleID.MatchString(selection.id) || selection.session == "" || len(selection.session) > 256 {
			return selection, 400, "a valid agent schedule and session_id are required"
		}
		if s.agentSchedules == nil {
			return selection, 503, "agent scheduler is unavailable"
		}
		c := s.agentSchedules
		c.mu.Lock()
		job, ok := c.jobs[scheduleKey(selection.session, selection.id)]
		c.mu.Unlock()
		if !ok {
			return selection, 404, "schedule not found in this conversation"
		}
		if selection.owner != "" {
			if c.service == nil {
				return selection, 503, "agent service is unavailable"
			}
			owner, err := c.service.SessionOwner(selection.session)
			if err != nil || namespaceApp(owner.ID) != selection.owner {
				return selection, 404, "schedule owner does not match"
			}
		}
		selection.owner = ""
		selection.agent = &job
	case "module_cron":
		if !moduleNameRe.MatchString(selection.owner) || selection.session != "" {
			return selection, 400, "a module timer requires its exact owner"
		}
		if s.cron == nil {
			return selection, 503, "module scheduler is unavailable"
		}
		c := s.cron
		c.mu.Lock()
		job, ok := c.jobs[scheduleKey(selection.owner, selection.id)]
		c.mu.Unlock()
		if !ok {
			return selection, 404, "schedule not found for this owner"
		}
		selection.module = &job
	default:
		return selection, 400, "kind must be agent or module_cron"
	}
	return selection, 0, ""
}
func (s *Server) handleScheduleDelete(w http.ResponseWriter, r *http.Request) {
	selection, status, detail := s.selectSchedule(r)
	if status != 0 {
		jsonErr(w, detail, status)
		return
	}
	var removed bool
	var err error
	if selection.agent != nil {
		removed, err = s.agentSchedules.remove(selection.session, selection.id)
	} else {
		removed, err = s.cron.remove(selection.owner, selection.id)
	}
	if err != nil {
		jsonErr(w, "delete schedule: "+err.Error(), 500)
		return
	}
	if !removed {
		jsonErr(w, "schedule no longer exists", 404)
		return
	}
	jsonOK(w, map[string]any{"removed": true})
}
func (s *Server) handleScheduleRuns(w http.ResponseWriter, r *http.Request) {
	selection, status, detail := s.selectSchedule(r)
	if status != 0 {
		jsonErr(w, detail, status)
		return
	}
	limit := scheduleRunsPerJob
	if raw := r.URL.Query().Get("limit"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > scheduleRunsPerJob {
			jsonErr(w, "limit must be between 1 and 50", 400)
			return
		}
		limit = value
	}
	before, err := decodeScheduleRunsCursor(r.URL.Query().Get("cursor"), selection)
	if err != nil {
		jsonErr(w, "invalid run history cursor", http.StatusBadRequest)
		return
	}
	var history *scheduleRunHistory
	if selection.agent != nil {
		history = s.agentSchedules.runHistory()
	} else {
		history = s.cron.runHistory()
	}
	runs, warning := history.list(selection.kind, selection.id, selection.session, selection.owner)
	if job := selection.agent; job != nil {
		known := map[string]bool{}
		for _, run := range runs {
			known[run.RequestID] = true
		}
		if job.Pending != nil && !known[job.Pending.Request.RequestID] {
			runs = append(runs, scheduleRun{ID: job.Pending.Request.RequestID, Kind: "agent", ScheduleID: job.ID, SessionID: job.SessionID,
				RequestID: job.Pending.Request.RequestID, State: job.LastState, Error: job.LastError, Request: runJSON(job.Pending.Request), RequestFormat: "json", Source: "scheduler_snapshot"})
		} else if job.Pending == nil && job.LastRequestID == "" && job.LastError != "" && len(runs) == 0 {
			runs = append(runs, scheduleRun{ID: "current", Kind: "agent", ScheduleID: job.ID, SessionID: job.SessionID,
				State: job.LastState, Error: job.LastError, Source: "scheduler_snapshot", PayloadUnavailable: true})
		}
		if job.LastRequestID != "" && !known[job.LastRequestID] {
			runs = append(runs, scheduleRun{ID: job.LastRequestID, Kind: "agent", ScheduleID: job.ID, SessionID: job.SessionID,
				RequestID: job.LastRequestID, TurnID: job.LastTurnID, State: job.LastState, StartedAt: job.LastRun, Source: "receipt", PayloadUnavailable: true})
		}
	} else if job := selection.module; len(runs) == 0 && !job.LastRun.IsZero() {
		state := "failed"
		if job.LastOK {
			state = "completed"
		}
		runs = append(runs, scheduleRun{ID: "last-known", Kind: "module_cron", ScheduleID: job.ID, Owner: job.Owner,
			FinishedAt: &job.LastRun, State: state, Error: job.LastError, Source: "scheduler_snapshot", PayloadUnavailable: true})
	}
	runs, hasMore, nextCursor := pageScheduleRuns(runs, selection, before, limit)
	if job := selection.agent; job != nil {
		terminal := []scheduleRun{}
		for i := range runs {
			if runs[i].RequestID == "" || s.agentSchedules.service == nil {
				continue
			}
			turn, durable, err := s.agentSchedules.service.ScheduleRunTurn(job.SessionID, runs[i].RequestID)
			if err != nil || !durable {
				continue
			}
			run := &runs[i]
			run.TurnID = turn.ID
			run.State = turn.State
			run.StartedAt = &turn.AcceptedAt
			run.FinishedAt = turn.FinishedAt
			run.Request = turn.Text
			run.RequestFormat = "text"
			run.Response = turn.Output
			run.ResponseFormat = "text"
			run.Error = turn.Error
			run.PayloadUnavailable = false
			if turn.TextTruncated {
				run.truncated("request")
			}
			if turn.OutputTruncated {
				run.truncated("response")
			}
			if run.Source == "scheduler_snapshot" {
				run.Source = "receipt"
			}
			if run.FinishedAt != nil {
				terminal = append(terminal, *run)
			}
		}
		if len(terminal) != 0 {
			history.upsertMany(terminal, false)
		}
	}
	for i := range runs {
		runs[i].bound()
	}
	_, latestWarning := history.list(selection.kind, selection.id, selection.session, selection.owner)
	if latestWarning != "" {
		warning = latestWarning
	}
	jsonOK(w, map[string]any{"runs": runs, "retained_limit": scheduleRunsPerJob, "has_more": hasMore, "next_cursor": nextCursor, "warning": warning})
}
