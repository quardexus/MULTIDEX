// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/dexus/plexus"
	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/securematerial"
)

const (
	plexusObserve     = 2 * time.Second
	plexusAttempts    = 3
	plexusSeedSteps   = 60
	plexusSeedBytes   = 48 << 10
	plexusStepBytes   = 1500
	plexusResultBytes = 32 << 10
)

// plexusCarriers run contour tasks as ordinary conversations of this device:
// the owner can open them, answer questions and stop them.
type plexusCarriers struct {
	layer    *plexusLayer
	mu       sync.Mutex
	sessions map[string]string      // conversation by task, kept across restarts
	runs     map[string]*plexus.Run // task by conversation, while it is carried
}

func (x *plexusCarriers) path() string { return filepath.Join(x.layer.dir(), "tasks.json") }

func (x *plexusCarriers) load() {
	if x.sessions != nil {
		return
	}
	x.sessions, x.runs = map[string]string{}, map[string]*plexus.Run{}
	if raw, err := os.ReadFile(x.path()); err == nil {
		_ = json.Unmarshal(raw, &x.sessions)
	}
}

// session opens the conversation of a task. fresh means it knows nothing yet.
func (x *plexusCarriers) session(run *plexus.Run) (id string, fresh bool, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.load()
	service := x.layer.s.conversations
	if id = x.sessions[run.Task.ID]; id != "" {
		if _, err := service.Get(id, 0, 1); err == nil {
			x.runs[id] = run
			return id, false, nil
		}
	}
	snapshot, err := service.Create()
	if err != nil {
		return "", false, err
	}
	x.sessions[run.Task.ID], x.runs[snapshot.ID] = snapshot.ID, run
	return snapshot.ID, true, x.save()
}

const plexusPlanner = "schedules" // beside the tasks in the list of conversations

// planner is the conversation that holds the schedules set up by other
// devices. It is empty when there is none yet and none is wanted.
func (x *plexusCarriers) planner(create bool) (string, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.load()
	service := x.layer.s.conversations
	if service == nil {
		return "", errors.New("the conversations of this device are not ready")
	}
	if id := x.sessions[plexusPlanner]; id != "" {
		if _, err := service.Get(id, 0, 1); err == nil {
			return id, nil
		}
	}
	if !create {
		return "", nil
	}
	snapshot, err := service.Create()
	if err != nil {
		return "", err
	}
	x.sessions[plexusPlanner] = snapshot.ID
	return snapshot.ID, x.save()
}

func (x *plexusCarriers) save() error {
	raw, err := json.Marshal(x.sessions)
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(x.path(), raw, 4<<20)
}

func (x *plexusCarriers) forget(session string, run *plexus.Run) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.runs[session] == run {
		delete(x.runs, session)
	}
}

// of finds the task a conversation works on.
func (x *plexusCarriers) of(session string) *plexus.Run {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.runs[session]
}

func (x *plexusCarriers) carry(ctx context.Context, run *plexus.Run) {
	service := x.layer.s.conversations
	if service == nil {
		return
	}
	session, fresh, err := x.session(run)
	if err != nil {
		x.layer.s.logPlexus("task %s: %v", run.Task.ID, err)
		return
	}
	defer x.forget(session, run)
	failure, visit := "", randomSessionID() // a request id is never used again, also after a restart
	for attempt := range plexusAttempts {
		route, ok := x.layer.offers.route(run.Task.Rule, x.layer.s.plexusLimits(run.Task.Kind))
		if !ok {
			return // the layer gives the task back when no model comes
		}
		text := "Continue the contour task from where it stopped. Do not repeat finished steps."
		if fresh {
			text = plexusTaskText(run)
		} else if attempt == 0 {
			text = "This device carries the contour task again. " + text + plexusProgress(run)
		}
		request := agent.SendRequest{RequestID: fmt.Sprintf("plexus-%s-%d-%s-%d", run.Task.ID, run.Epoch, visit, attempt), Text: text, Provider: route.Provider, Model: route.Model, Effort: route.Effort}
		receipt, err := service.Start(session, request)
		if err != nil {
			failure = err.Error()
			x.layer.s.logPlexus("task %s: %v", run.Task.ID, err)
		} else {
			turn, lost := x.observe(ctx, run, session, receipt.TurnID, request.RequestID)
			if lost {
				return
			}
			if turn.State == "completed" {
				_ = run.Finish(plexus.TaskDone, clipPlexus(turn.Output, plexusResultBytes))
				return
			}
			if turn.Cause == "user_stop" {
				_ = run.Finish(plexus.TaskCancelled, "Stopped by a person on this device.")
				return
			}
			failure, fresh = turn.Error, false
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(10*(attempt+1)) * time.Second):
		}
	}
	_ = run.Finish(plexus.TaskFailed, clipPlexus(failure, plexusResultBytes))
}

// observe writes the progress of a turn into the contour until it ends.
func (x *plexusCarriers) observe(ctx context.Context, run *plexus.Run, session, turnID, requestID string) (agent.Turn, bool) {
	service, saved := x.layer.s.conversations, 0
	for {
		snapshot, err := service.Get(session, 0, 2)
		if err == nil {
			for _, turn := range append(snapshot.Turns, activeTurn(snapshot)...) {
				if turn.RequestID != requestID {
					continue
				}
				for k := saved; k < len(turn.Steps); k++ {
					step := turn.Steps[k]
					if step.Receipt == nil && turn.FinishedAt == nil && k == len(turn.Steps)-1 {
						break // still at work: its answer is what matters
					}
					saved = k + 1
					if text := plexusStepText(step); text != "" {
						if err := run.Save(text, nil); err != nil {
							_, _ = service.Stop(session, turnID)
							return agent.Turn{}, true
						}
					}
				}
				if turn.FinishedAt != nil {
					return turn, false
				}
			}
		}
		select {
		case <-ctx.Done():
			// Another device carries the task now, or this one is closing.
			_, _ = service.Stop(session, turnID)
			return agent.Turn{}, true
		case <-time.After(plexusObserve):
		}
	}
}

func activeTurn(snapshot agent.Snapshot) []agent.Turn {
	if snapshot.Active == nil {
		return nil
	}
	return []agent.Turn{*snapshot.Active}
}

func plexusStepText(step agent.ToolStep) string {
	var out strings.Builder
	if step.Commentary != "" {
		out.WriteString(step.Commentary + "\n")
	}
	if step.Request != nil {
		out.WriteString(step.Request.Name + " " + clipPlexus(string(step.Request.Args), 300))
	}
	if r := step.Receipt; r != nil {
		switch {
		case r.OK:
			out.WriteString(" → done")
			if preview := clipPlexus(string(r.Result), 400); preview != "" {
				out.WriteString(": " + preview)
			}
		case r.Error != nil:
			out.WriteString(" → failed: " + r.Error.Code + " " + clipPlexus(r.Error.Message, 300))
		}
	}
	return clipPlexus(strings.TrimSpace(out.String()), plexusStepBytes)
}

func clipPlexus(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "…"
}

func plexusTaskText(run *plexus.Run) string {
	return "Contour task: " + run.Task.Title + "\n\n" + run.Task.Text +
		"\n\nThis task belongs to a Plexus contour and outlives this device: its progress is saved, and another device goes on if this one disappears. " +
		"Act on other devices through apps.call with app \"plexus\" (devices, look, act, send_app). Give every action a short stable step name, so that it is never done twice. " +
		"End with a clear result for the owner." + plexusProgress(run)
}

// plexusProgress tells a new carrier what has already happened.
func plexusProgress(run *plexus.Run) string {
	steps, orders := run.Steps(), run.Orders()
	if len(steps)+len(orders) == 0 {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n\nAlready done by whoever carried it before:\n")
	for _, s := range steps[max(0, len(steps)-plexusSeedSteps):] {
		out.WriteString("- " + strings.ReplaceAll(s.Text, "\n", " ") + "\n")
	}
	if len(orders) > 0 {
		out.WriteString("\nOrders to devices and their answers:\n")
		for _, o := range orders[max(0, len(orders)-plexusSeedSteps):] {
			out.WriteString("- step " + o.Effect + ": " + o.Call.Tool + " " + clipPlexus(string(o.Call.Args), 200) + " → " + o.State)
			if o.Receipt != nil && o.Receipt.Error != "" {
				out.WriteString(" (" + clipPlexus(o.Receipt.Error, 200) + ")")
			}
			out.WriteString("\n")
		}
	}
	return clipPlexus(out.String(), plexusSeedBytes)
}
