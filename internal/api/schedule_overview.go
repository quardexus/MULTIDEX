// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"net/http"
	"sort"
	"time"

	"github.com/quardexus/multidex/internal/agent"
)

// The shell's overview unifies two independent schedulers without changing
// their ownership or mutation APIs. Keep this DTO explicit: cron arguments,
// pending agent requests and error payloads must not enter the global view.
type scheduleOverviewItem struct {
	Kind         string           `json:"kind"`
	ID           string           `json:"id"`
	Owner        agent.AgentOwner `json:"owner"`
	SessionID    string           `json:"session_id,omitempty"`
	SessionTitle string           `json:"session_title,omitempty"`
	Title        string           `json:"title,omitempty"`
	Schedule     string           `json:"schedule"`
	Timezone     string           `json:"timezone"`
	Enabled      bool             `json:"enabled"`
	NextRun      *time.Time       `json:"next_run,omitempty"`
	LastRun      *time.Time       `json:"last_run,omitempty"`
	LastState    string           `json:"last_state,omitempty"`
	Exhausted    bool             `json:"exhausted,omitempty"`
	To           string           `json:"to,omitempty"`
	Tool         string           `json:"tool,omitempty"`
}

func overviewTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

func moduleCronTimezone(next time.Time) string {
	if next.IsZero() {
		next = time.Now()
	}
	local := next.In(time.Local)
	zone := local.Location().String()
	offset := "UTC" + local.Format("-07:00")
	if zone == "Local" || zone == "UTC" {
		return offset
	}
	return zone + " (" + offset + ")"
}

func (s *Server) handleScheduleOverview(w http.ResponseWriter, r *http.Request) {
	items := []scheduleOverviewItem{}
	unavailable := []string{}
	if s.cron == nil {
		unavailable = append(unavailable, "module_cron")
	} else {
		s.cron.mu.Lock()
		for _, job := range s.cron.jobs {
			item := scheduleOverviewItem{Kind: "module_cron", ID: job.ID,
				Owner: agent.AgentOwner{Kind: "app", ID: job.Owner}, Schedule: job.Schedule,
				Timezone: moduleCronTimezone(job.NextRun), Enabled: job.Enabled, NextRun: overviewTime(job.NextRun), To: job.To, Tool: job.Tool}
			if !job.LastRun.IsZero() {
				last := job.LastRun
				item.LastRun = &last
				item.LastState = "failed"
				if job.LastOK {
					item.LastState = "completed"
				}
			}
			items = append(items, item)
		}
		s.cron.mu.Unlock()
	}
	if s.agentSchedules == nil {
		unavailable = append(unavailable, "agent")
	} else {
		c := s.agentSchedules
		c.mu.Lock()
		jobs := make([]agentSchedule, 0, len(c.jobs))
		for _, job := range c.jobs {
			jobs = append(jobs, job)
		}
		c.mu.Unlock()
		// Storage and receipt reads run outside the scheduler lock. Reading this
		// projection neither admits occurrences nor changes their next run.
		sessions := map[string]agent.Snapshot{}
		for _, job := range jobs {
			view, known := sessions[job.SessionID]
			if !known {
				if c.service != nil {
					view, _ = c.service.Get(job.SessionID, 0, 1)
				}
				sessions[job.SessionID] = view
			}
			item := scheduleOverviewItem{Kind: "agent", ID: job.ID, Owner: view.Owner,
				SessionID: job.SessionID, SessionTitle: view.Title, Title: job.Title,
				Schedule: job.Schedule, Timezone: "UTC", Enabled: job.Enabled, NextRun: overviewTime(job.NextRun),
				LastRun: job.LastRun, LastState: job.LastState, Exhausted: job.Exhausted}
			item.Owner.ID = namespaceApp(item.Owner.ID)
			if c.service != nil && job.LastRequestID != "" {
				if receipt, err := c.service.FindRequest(job.SessionID, job.LastRequestID); err == nil {
					item.LastState = receipt.State
				}
			}
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Owner.ID != b.Owner.ID {
			return a.Owner.ID < b.Owner.ID
		}
		if a.SessionID != b.SessionID {
			return a.SessionID < b.SessionID
		}
		return a.ID < b.ID
	})
	jsonOK(w, map[string]any{"schedules": items, "unavailable": unavailable})
}
