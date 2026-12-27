// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/quardexus/dexus/plexus"
	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/appbus"
	"github.com/quardexus/multidex/internal/appcontract"
)

const (
	plexusDefaultWait = 60 * time.Second
	plexusMaxWait     = time.Hour
)

func (s *Server) logPlexus(format string, args ...any) { log.Printf("Plexus: "+format, args...) }

// plexusDeclaration is the contract of the "plexus" virtual application: the
// agent, modules and MCP clients act on the owner's other devices through it.
func plexusDeclaration() *appcontract.Declaration {
	type fields = map[string]interface{}
	text := func(description string) fields { return fields{"type": "string", "description": description} }
	input := func(properties fields, required ...interface{}) fields {
		properties["contour"] = text("Name or id of the contour. Omit when this device is in one contour only.")
		return fields{"type": "object", "properties": properties, "required": append([]interface{}{}, required...), "additionalProperties": false}
	}
	device := text("Name, short id or full id from devices; \"here\" is this device.")
	wait := fields{"type": "integer", "minimum": 0, "maximum": 3600, "default": 60, "description": "Seconds to wait for the answer. The order stays and is carried out later even when the wait ends."}
	args := fields{"type": "object", "description": "Arguments of that tool, exactly as it takes them on this device."}
	rule := fields{"type": "object", "additionalProperties": false, "properties": fields{
		"where":   fields{"type": "string", "enum": []interface{}{plexusAuto, plexusHere, plexusContour, plexusCloud}},
		"private": fields{"type": "boolean", "description": "Only models on the owner's own hardware."},
		"free":    fields{"type": "boolean", "description": "Never a paid API."},
		"models":  fields{"type": "array", "maxItems": 16, "items": fields{"type": "string"}, "description": "Accepted routes or parts of model names, best first."}}}
	object := fields{"type": "object"}
	// Looking shows another device as well: an application asks the owner first.
	tool := func(name, title, description, effect string, in fields) appcontract.Tool {
		return appcontract.Tool{Name: name, Title: title, Description: description, Input: in, Output: object, SideEffects: effect, RequireGrant: true,
			TimeoutMS: appcontract.MaxToolTimeoutMS, Transport: "http"}
	}
	return &appcontract.Declaration{Version: "1.0", Transport: "http", HTTPBase: "platform/plexus", Tools: []appcontract.Tool{
		tool("devices", "Devices of the owner", "The whole picture: contours, their devices, who is online, models, planned work, tasks, orders that wait or need a person, and errors.", "read", input(fields{})),
		tool("look", "Look at a device", "Runs a tool that changes nothing on another device and returns its result: apps.list, apps.installed (also apps without tools), apps.describe, apps.call for read capabilities, sources.*, apps.build_status, schedules.list, stacks.list, host.call with settings.get, main_agent.call with list or get. The device must be online.", "read",
			input(fields{"device": device, "tool": text("Exact tool name."), "args": args}, "device", "tool")),
		tool("act", "Act on a device", "Orders a device to run a tool that changes something: apps.call, apps.stage, apps.build and apps.install to build there, schedules.put, host.call with modules.start or modules.stop. A device that is away carries the order out when it is back. The answer has a state and says what to do next: open, ok, failed, news (not executed, the target changed), unknown (check before repeating), approval (a person confirms on another device).", "write",
			input(fields{"device": device, "tool": text("Exact tool name."), "args": args, "step": text("Stable name of this step. The same step is never done twice."), "wait_seconds": wait,
				"expires_minutes": fields{"type": "integer", "minimum": 1, "maximum": 525600, "description": "Forget the order if the device does not come back in time."}}, "device", "tool")),
		tool("order", "Look up an order", "Waits for the answer to an earlier act or send_app.", "read", input(fields{"order": text("Order id."), "wait_seconds": wait}, "order")),
		tool("recall", "Withdraw an order", "Withdraws an order that has not been started yet.", "write", input(fields{"order": text("Order id.")}, "order")),
		tool("send_app", "Send an application to a device", "Copies an installed application, or one just built here, to another device and installs it there. from may be another device: that brings an application here or moves it between two others.", "write",
			input(fields{"app": text("Installed application. Omit with build_ref."), "build_ref": text("Successful build of this conversation."), "from": device, "to": device, "wait_seconds": wait}, "to")),
		tool("give_task", "Give a task to the contour", "Starts work that outlives this device: whichever device has an allowed model carries it, and another one goes on if it disappears.", "write",
			input(fields{"title": text("Short name."), "text": text("What to do and what the result must be. The carrier sees only this text."), "device": text("Only this device may carry it. Omit for any."),
				"kind": fields{"type": "string", "enum": []interface{}{"current", "background"}, "default": "background"}, "rule": rule}, "title", "text")),
		tool("task", "Look at a task", "Saved steps, orders and the result of a contour task.", "read", input(fields{"task": text("Task id.")}, "task")),
		tool("cancel_task", "Cancel a task", "Closes a contour task that is not needed any more.", "write", input(fields{"task": text("Task id."), "reason": text("Why.")}, "task")),
	}}
}

type plexusCall struct {
	Contour string          `json:"contour"`
	Device  string          `json:"device"`
	Tool    string          `json:"tool"`
	Args    json.RawMessage `json:"args"`
	Step    string          `json:"step"`
	Wait    *int            `json:"wait_seconds"`
	Expires int             `json:"expires_minutes"`
	Order   string          `json:"order"`
	App     string          `json:"app"`
	Build   string          `json:"build_ref"`
	From    string          `json:"from"`
	To      string          `json:"to"`
	Title   string          `json:"title"`
	Text    string          `json:"text"`
	Kind    string          `json:"kind"`
	Rule    plexus.Rule     `json:"rule"`
	Task    string          `json:"task"`
	Reason  string          `json:"reason"`
}

func plexusFailure(err error) appbus.CallResponse {
	failed := &appbus.CallError{Code: "plexus_failed", Message: strings.TrimPrefix(err.Error(), "plexus: ")}
	if errors.Is(err, plexus.ErrOffline) || errors.Is(err, plexus.ErrGone) {
		failed.Code, failed.Hint, failed.Retryable = "device_offline", "Reading needs the device online. An order with act waits for it.", true
	}
	return appbus.CallResponse{Error: failed}
}

func (s *Server) callPlexusTool(ctx context.Context, principal, tool string, args map[string]interface{}) appbus.CallResponse {
	node := s.plexus.running()
	if node == nil {
		return appbus.CallResponse{Error: &appbus.CallError{Code: "plexus_off", Message: "Plexus is off on this device.", Hint: "The owner turns it on in Multidex on the Plexus page."}}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return plexusFailure(err)
	}
	var in plexusCall
	if err := json.Unmarshal(raw, &in); err != nil {
		return plexusFailure(err)
	}
	if strings.HasPrefix(principal, "agent:mcp/") {
		if denied := s.authorizeMCPPlexus(tool, in); denied != nil {
			return appbus.CallResponse{Error: &appbus.CallError{Code: denied.Code, Message: denied.Message, Hint: denied.Hint}}
		}
	}
	application, through := s.plexusApplication(principal)
	if through {
		// The bus asks a module for the owner's word, not the agent of a module.
		if denied := s.appBus.AuthorizeAppTool(application, "plexus", tool); denied != nil {
			return appbus.CallResponse{Error: denied}
		}
	}
	if err := plexusReach(application != "", tool, in.Tool); err != nil {
		return plexusFailure(err)
	}
	if tool == "devices" {
		return s.plexusPicture(node, in.Contour)
	}
	contour, err := plexusContourOf(node, in.Contour)
	if err != nil {
		return plexusFailure(err)
	}
	c := &plexusCaller{s: s, node: node, contour: contour, principal: principal, in: in}
	var result any
	switch tool {
	case "look":
		result, err = c.look(ctx)
	case "act":
		result, err = c.act(ctx)
	case "order":
		result, err = c.answer(ctx)
	case "recall":
		result, err = map[string]bool{"recalled": true}, node.Recall(contour, in.Order)
	case "send_app":
		result, err = c.send(ctx)
	case "give_task":
		result, err = c.give()
	case "task":
		result, err = node.TaskOf(contour, in.Task)
	case "cancel_task":
		result, err = map[string]bool{"cancelled": true}, node.Cancel(contour, in.Task, in.Reason)
	default:
		return appbus.CallResponse{Error: &appbus.CallError{Code: "unknown_tool", Message: "Plexus has no such tool."}}
	}
	if err != nil {
		return plexusFailure(err)
	}
	return appbus.CallResponse{OK: true, Result: result}
}

// plexusApplication names the module a call comes from; through: from the
// agent of that module, not from the module itself.
func (s *Server) plexusApplication(principal string) (name string, through bool) {
	if app, ok := strings.CutPrefix(principal, "app:"); ok {
		return app, false
	}
	session, ok := strings.CutPrefix(principal, "agent:")
	if !ok || strings.HasPrefix(session, "mcp/") {
		return "", false
	}
	owner, err := s.conversations.SessionOwner(session)
	if err != nil {
		return "unknown", true
	}
	if owner == agent.MainAgentOwner() {
		return "", false
	}
	return namespaceApp(owner.ID), true
}

// plexusReach refuses what nobody may reach through another device: the inner
// tools of the layer, and for applications the settings, conversations and
// schedules of the owner.
func plexusReach(application bool, tool, inner string) error {
	if tool != "look" && tool != "act" {
		return nil
	}
	if strings.HasPrefix(inner, "plexus.") {
		return errors.New("this tool belongs to Plexus itself; send_app moves applications")
	}
	if application && (inner == "host.call" || inner == "main_agent.call" || strings.HasPrefix(inner, "schedules.")) {
		return errors.New("an application has no access to the settings, conversations and schedules of a device")
	}
	return nil
}

func plexusContourOf(node *plexus.Node, name string) (string, error) {
	ids := node.Contours()
	if name == "" {
		if len(ids) == 1 {
			return ids[0], nil
		}
		if len(ids) == 0 {
			return "", errors.New("this device is not in any contour yet; the owner creates or joins one on the Plexus page")
		}
	}
	var names, found []string
	for _, id := range ids {
		o, err := node.Overview(id)
		if err != nil {
			continue
		}
		names = append(names, o.Name)
		if id == name || strings.EqualFold(o.Name, name) {
			found = append(found, id)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return "", fmt.Errorf("choose one contour: %s", strings.Join(names, ", "))
}

// plexusCaller is one call of the virtual application.
type plexusCaller struct {
	s         *Server
	node      *plexus.Node
	contour   string
	principal string
	in        plexusCall
}

func (c *plexusCaller) device(name string) (plexus.NodeID, string, error) {
	devices, err := c.node.Devices(c.contour)
	if err != nil {
		return "", "", err
	}
	name = strings.TrimSpace(name)
	var names []string
	var found []plexus.NodeView
	for _, d := range devices {
		names = append(names, d.Name)
		if string(d.ID) == name || d.ID.Short() == name || strings.EqualFold(d.Name, name) || d.Self && (name == "" || strings.EqualFold(name, "here")) {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		return "", "", fmt.Errorf("no single device %q; the contour has: %s", name, strings.Join(names, ", "))
	}
	return found[0].ID, found[0].Name, nil
}

// run is the contour task the calling conversation works on, if any.
func (c *plexusCaller) run() *plexus.Run {
	session, ok := strings.CutPrefix(c.principal, "agent:")
	if !ok {
		return nil
	}
	if run := c.s.plexus.carriers.of(session); run != nil && run.Contour() == c.contour {
		return run
	}
	return nil
}

func (c *plexusCaller) action(node plexus.NodeID, tool string, args json.RawMessage) plexus.Action {
	return plexus.Action{Node: node, Call: plexus.Call{Tool: tool, Args: args}, Agent: c.principal, Session: c.principal, Step: strings.TrimSpace(c.in.Step), TTL: time.Duration(c.in.Expires) * time.Minute}
}

func (c *plexusCaller) wait(ctx context.Context) (context.Context, context.CancelFunc) {
	wait := plexusDefaultWait
	if c.in.Wait != nil {
		wait = min(time.Duration(*c.in.Wait)*time.Second, plexusMaxWait)
	}
	return context.WithTimeout(ctx, wait)
}

func (c *plexusCaller) look(ctx context.Context) (any, error) {
	node, name, err := c.device(c.in.Device)
	if err != nil {
		return nil, err
	}
	action := c.action(node, c.in.Tool, c.in.Args)
	if run := c.run(); run != nil {
		action.Task = run.Task.ID
	}
	raw, err := c.node.Read(ctx, c.contour, action)
	if err != nil {
		return nil, err
	}
	return map[string]any{"device": name, "result": raw}, nil
}

func (c *plexusCaller) act(ctx context.Context) (any, error) {
	node, name, err := c.device(c.in.Device)
	if err != nil {
		return nil, err
	}
	return c.order(ctx, name, c.action(node, c.in.Tool, c.in.Args))
}

func (c *plexusCaller) order(ctx context.Context, device string, action plexus.Action) (any, error) {
	ctx, cancel := c.wait(ctx)
	defer cancel()
	var i plexus.IntentState
	var err error
	if run := c.run(); run != nil {
		if action.Step != "" {
			action.Step = run.Task.ID + "/" + action.Step
		}
		i, err = run.Order(ctx, action)
	} else {
		if action.Step != "" {
			action.Step = c.principal + "/" + action.Step
		}
		i, err = c.node.Order(ctx, c.contour, action, true)
	}
	if err != nil {
		return nil, err
	}
	return c.describe(device, i), nil
}

func (c *plexusCaller) answer(ctx context.Context) (any, error) {
	ctx, cancel := c.wait(ctx)
	defer cancel()
	i, err := c.node.Answer(ctx, c.contour, c.in.Order, c.principal)
	if err != nil {
		return nil, err
	}
	_, name, err := c.device(string(i.Owner))
	if err != nil {
		name = i.Owner.Short()
	}
	return c.describe(name, i), nil
}

var plexusNext = map[string]string{
	plexus.StateOpen:     "The device has not answered yet. The order stays; look it up with order.",
	plexus.StateApproval: "A person must confirm this on another device of the contour, on the Plexus page.",
	plexus.StateNews:     "Nothing was executed. Look at the target again; if the action is still right, order it once more.",
	plexus.StateUnknown:  "It may have happened. Look at the result; do not repeat it blindly.",
	plexus.StateRepeat:   "This step was done before; here is that answer.",
	plexus.StateConflict: "This step name was used for another action. Choose another name.",
}

func (c *plexusCaller) describe(device string, i plexus.IntentState) any {
	out := map[string]any{"order": i.ID, "device": device, "state": i.State}
	if hint := plexusNext[i.State]; hint != "" {
		out["next"] = hint
	}
	if r := i.Receipt; r != nil {
		if len(r.Result) > 0 {
			out["result"] = r.Result
		}
		if r.Error != "" {
			out["message"] = r.Error
		}
		if i.State == plexus.StateNews {
			changes := []map[string]any{}
			for _, b := range r.Now {
				history, err := c.node.History(c.contour, i.Owner, b.Resource)
				if err != nil || len(history) == 0 {
					continue
				}
				last := history[0]
				change := map[string]any{"target": b.Resource, "state": last.State}
				if last.ID != "" {
					change["tool"], change["by"], change["args"] = last.Call.Tool, last.By.Short(), last.Call.Args
				}
				changes = append(changes, change)
			}
			out["changes"] = changes
		}
	}
	return out
}

// send moves an application between devices: the receiving one copies it from
// the source and installs it.
func (c *plexusCaller) send(ctx context.Context) (any, error) {
	from, source, err := c.device(c.in.From)
	if err != nil {
		return nil, err
	}
	to, target, err := c.device(c.in.To)
	if err != nil {
		return nil, err
	}
	if from == to {
		return nil, errors.New("from and to are the same device")
	}
	if (c.in.App == "") == (c.in.Build == "") {
		return nil, errors.New("name either app or build_ref")
	}
	ask := map[string]string{"app": c.in.App, "build_ref": c.in.Build}
	if session, ok := strings.CutPrefix(c.principal, "agent:"); ok && from == c.node.ID() {
		ask["session"] = session // a build of this very conversation
	}
	args, _ := json.Marshal(ask)
	raw, err := c.node.Read(ctx, c.contour, c.action(from, plexusToolPackage, args))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	var offer plexusPackage
	if err := json.Unmarshal(raw, &offer); err != nil {
		return nil, err
	}
	args, err = json.Marshal(map[string]any{"app": offer.App, "version": offer.Version, "sha256": offer.SHA256, "from": from})
	if err != nil {
		return nil, err
	}
	return c.order(ctx, target, c.action(to, plexusToolInstall, args))
}

func (c *plexusCaller) give() (any, error) {
	task := plexus.Task{Title: strings.TrimSpace(c.in.Title), Text: c.in.Text, Kind: c.in.Kind, Agent: c.principal, Rule: c.s.plexusRule(c.in.Kind, c.in.Rule)}
	if c.in.Device != "" {
		node, _, err := c.device(c.in.Device)
		if err != nil {
			return nil, err
		}
		task.On = node
	}
	if run := c.run(); run != nil {
		task.Parent = run.Task.ID
	}
	given, err := c.node.Give(c.contour, task)
	if err != nil {
		return nil, err
	}
	return map[string]any{"task": given.ID, "title": given.Title, "rule": given.Rule}, nil
}

type plexusDevicePicture struct {
	Name     string          `json:"name"`
	ID       string          `json:"id"`
	Here     bool            `json:"here,omitempty"`
	Online   bool            `json:"online"`
	Seen     *time.Time      `json:"last_seen,omitempty"`
	System   string          `json:"system,omitempty"`
	Version  string          `json:"multidex,omitempty"`
	Rights   []string        `json:"rights"`
	Models   []string        `json:"models,omitempty"`
	Schedule json.RawMessage `json:"schedule,omitempty"`
}

type plexusContourPicture struct {
	ID      string                `json:"id"`
	Name    string                `json:"name"`
	Devices []plexusDevicePicture `json:"devices"`
	Tasks   []map[string]any      `json:"tasks"`
	Waiting []map[string]any      `json:"waiting"`
	Errors  []map[string]any      `json:"errors"`
	Missing uint64                `json:"records_this_device_lost,omitempty"`
}

const maxPlexusListed = 40

// plexusPicture is the overview in a form a model reads at once.
func (s *Server) plexusPicture(node *plexus.Node, contour string) appbus.CallResponse {
	ids := node.Contours()
	if contour != "" {
		id, err := plexusContourOf(node, contour)
		if err != nil {
			return plexusFailure(err)
		}
		ids = []string{id}
	}
	out := []plexusContourPicture{}
	for _, id := range ids {
		o, err := node.Overview(id)
		if err != nil {
			continue
		}
		names := map[plexus.NodeID]string{}
		for _, d := range o.Nodes {
			names[d.ID] = d.Name
		}
		p := plexusContourPicture{ID: o.ID, Name: o.Name, Devices: []plexusDevicePicture{}, Tasks: []map[string]any{}, Waiting: []map[string]any{}, Errors: []map[string]any{}, Missing: o.Behind}
		for _, d := range o.Nodes {
			view := plexusDevicePicture{Name: d.Name, ID: d.ID.Short(), Here: d.Self, Online: d.Online, Rights: d.Rights}
			if !d.Online && !d.Seen.IsZero() {
				view.Seen = &d.Seen
			}
			if d.Passport != nil {
				view.System, view.Version, view.Schedule = d.Passport.OS+"/"+d.Passport.Arch, d.Passport.Version, d.Passport.Schedule
				for _, m := range d.Passport.Models {
					view.Models = append(view.Models, m.Name+" ("+m.Place+")")
				}
			}
			p.Devices = append(p.Devices, view)
		}
		finished := 0
		for _, t := range o.Tasks {
			if t.State != "waiting" && t.State != "running" {
				if finished++; finished > 10 {
					continue
				}
			}
			view := map[string]any{"task": t.ID, "title": t.Title, "state": t.State, "steps": t.Steps}
			if t.Holder != "" {
				view["device"] = names[t.Holder]
			}
			if t.Result != "" {
				view["result"] = clipPlexus(t.Result, 300)
			} else if t.Last != "" {
				view["last"] = clipPlexus(t.Last, 200)
			}
			p.Tasks = append(p.Tasks, view)
		}
		for _, i := range o.Open[:min(len(o.Open), maxPlexusListed)] {
			p.Waiting = append(p.Waiting, map[string]any{"order": i.ID, "device": names[i.Owner], "tool": i.Call.Tool, "args": clipPlexus(string(i.Call.Args), 200), "state": i.State})
		}
		for _, f := range o.Faults[:min(len(o.Faults), maxPlexusListed)] {
			p.Errors = append(p.Errors, map[string]any{"device": names[f.Node], "source": f.Source, "text": f.Text, "at": time.UnixMilli(f.At).UTC()})
		}
		out = append(out, p)
	}
	return appbus.CallResponse{OK: true, Result: map[string]any{"contours": out}}
}

// plexusLimits are the models this device lets such work use.
func (s *Server) plexusLimits(kind string) plexus.Rule {
	choice := s.plexus.chooses()
	limits := choice.Background
	if kind == "current" {
		limits = choice.Current
	}
	return plexus.Rule{Where: limits.Where, Private: limits.Private, Free: limits.Free, Models: limits.Models}
}

// plexusRule joins what the owner allows for this kind of work with what the
// task asks for; the stricter of the two wins.
func (s *Server) plexusRule(kind string, asked plexus.Rule) plexus.Rule {
	allowed := s.plexusLimits(kind)
	rule := plexus.Rule{Where: asked.Where, Private: asked.Private || allowed.Private, Free: asked.Free || allowed.Free, Models: asked.Models}
	if allowed.Where != "" && allowed.Where != plexusAuto {
		rule.Where = allowed.Where
	}
	if len(allowed.Models) > 0 {
		rule.Models = slices.DeleteFunc(slices.Clone(asked.Models), func(m string) bool { return !slices.Contains(allowed.Models, m) })
		if len(rule.Models) == 0 {
			rule.Models = slices.Clone(allowed.Models)
		}
	}
	return rule
}

// plexusSummary names the owner's other devices to the agent. Without them it
// says only that Plexus is there, and nothing to accounts that may not use it.
func (s *Server) plexusSummary() string {
	if !s.plexus.allowed() {
		return ""
	}
	node, contours := s.plexus.running(), []string{}
	if node != nil {
		contours = node.Contours()
	}
	var lines []string
	for _, id := range contours {
		o, err := node.Overview(id)
		if err != nil || !o.Readable || len(o.Nodes) < 2 {
			continue
		}
		self, others := "", []string{}
		for _, d := range o.Nodes {
			state := "offline"
			switch {
			case d.Self:
				self = d.Name
				continue
			case d.Online:
				state = "online"
			}
			if d.Passport != nil && d.Passport.OS != "" {
				state += ", " + d.Passport.OS
			}
			if others = append(others, d.Name+" ("+state+")"); len(others) == 12 {
				break
			}
		}
		lines = append(lines, fmt.Sprintf("Other devices of the owner (Plexus contour %q, this device is %s): %s. Act on them with apps.call, app \"plexus\": devices, look, act, send_app, give_task; read features/devices first.\n", o.Name, self, strings.Join(others, ", ")))
	}
	if len(lines) == 0 {
		return "Plexus (the owner's computers work as one) is available here, no other device has joined yet: read features/devices to explain or use it.\n"
	}
	return strings.Join(lines, "")
}
