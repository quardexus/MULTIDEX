// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/quardexus/multidex/internal/consoletext"
)

type agentCatalogMsg struct {
	catalog AgentCatalogSnapshot
	err     error
}
type agentConvsMsg struct {
	items []AgentConversationSummary
	err   error
}
type agentConvDetailMsg struct {
	detail AgentConversationDetail
	err    error
}
type agentTurnEventMsg struct {
	ev AgentStreamEvent
	ok bool
}
type agentActionMsg struct {
	notice string
	err    error
}
type moduleConsoleInfoMsg struct {
	module string
	info   ModuleConsoleInfo
	err    error
}
type moduleConsoleReadyMsg struct {
	module string
	err    error
}
type mcpSettingsMsg struct {
	snapshot MCPSettingsSnapshot
	err      error
}

type agentQuestionModal struct {
	Record   AgentPendingQuestion
	QIdx     int
	Cursor   int
	Selected map[int]map[int]bool
	Other    map[int]string
	Typing   bool
}

type agentState struct {
	catalog       AgentCatalogSnapshot
	conversations []AgentConversationSummary
	convListOpen  bool
	convCursor    int
	active        *AgentConversationDetail
	providerIdx   int
	modelIdx      int
	effortIdx     int
	modeIdx       int
	composer      string
	showReasoning bool
	streaming     bool
	streamCh      chan AgentStreamEvent
	question      *agentQuestionModal
	loaded        bool
}

var agentModes = []string{"agent", "plan", "chat"}

func (state model) hasAgentWorkspace() bool {
	_, ok := state.options.Workspace.(AgentWorkspace)
	return ok
}

func (state model) agentWorkspace() (AgentWorkspace, bool) {
	w, ok := state.options.Workspace.(AgentWorkspace)
	return w, ok
}

func (state model) moduleConsoleWorkspace() (ModuleConsoleWorkspace, bool) {
	w, ok := state.options.Workspace.(ModuleConsoleWorkspace)
	return w, ok
}

func (state model) mcpWorkspace() (PlatformMCPWorkspace, bool) {
	w, ok := state.options.Workspace.(PlatformMCPWorkspace)
	return w, ok
}

func (state *model) refreshAgentScreen() tea.Cmd {
	aw, ok := state.agentWorkspace()
	if !ok {
		return nil
	}
	return tea.Batch(
		state.command(func(ctx context.Context) tea.Msg {
			cat, err := aw.AgentCatalog(ctx)
			return agentCatalogMsg{catalog: cat, err: err}
		}),
		state.command(func(ctx context.Context) tea.Msg {
			items, err := aw.ListConversations(ctx)
			return agentConvsMsg{items: items, err: err}
		}),
	)
}

func (state *model) loadAgentConversation(id string) tea.Cmd {
	aw, ok := state.agentWorkspace()
	if !ok || id == "" {
		return nil
	}
	return state.command(func(ctx context.Context) tea.Msg {
		detail, err := aw.GetConversation(ctx, id)
		return agentConvDetailMsg{detail: detail, err: err}
	})
}

func (state *model) refreshMCPSettings() tea.Cmd {
	mw, ok := state.mcpWorkspace()
	if !ok {
		return nil
	}
	return state.command(func(ctx context.Context) tea.Msg {
		snap, err := mw.MCPSettings(ctx)
		return mcpSettingsMsg{snapshot: snap, err: err}
	})
}

func (state *model) refreshModuleConsoleInfo(name string) tea.Cmd {
	cw, ok := state.moduleConsoleWorkspace()
	if !ok || name == "" {
		return nil
	}
	return state.command(func(ctx context.Context) tea.Msg {
		info, err := cw.ModuleConsoleCapability(ctx, name)
		return moduleConsoleInfoMsg{module: name, info: info, err: err}
	})
}

func waitAgentStreamCmd(ch chan AgentStreamEvent) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-ch
		return agentTurnEventMsg{ev: ev, ok: ok}
	}
}

func (state model) currentAgentProvider() (AgentProviderOption, bool) {
	if len(state.agent.catalog.Providers) == 0 {
		return AgentProviderOption{}, false
	}
	idx := clamp(state.agent.providerIdx, 0, len(state.agent.catalog.Providers)-1)
	return state.agent.catalog.Providers[idx], true
}

func (state model) currentAgentModel() string {
	prov, ok := state.currentAgentProvider()
	if !ok || len(prov.Models) == 0 {
		if state.agent.active != nil {
			return state.agent.active.Model
		}
		return ""
	}
	return prov.Models[clamp(state.agent.modelIdx, 0, len(prov.Models)-1)]
}

func (state model) currentAgentEffort() string {
	prov, ok := state.currentAgentProvider()
	if !ok || len(prov.Efforts) == 0 {
		return ""
	}
	return prov.Efforts[clamp(state.agent.effortIdx, 0, len(prov.Efforts)-1)]
}

func (state model) currentAgentMode() string {
	return agentModes[clamp(state.agent.modeIdx, 0, len(agentModes)-1)]
}

func (state *model) syncPendingQuestion() {
	if state.agent.active == nil || len(state.agent.active.Questions) == 0 {
		state.agent.question = nil
		return
	}
	q := state.agent.active.Questions[0]
	if state.agent.question != nil && state.agent.question.Record.QuestionID == q.QuestionID {
		return
	}
	sel := make(map[int]map[int]bool, len(q.Questions))
	for i := range q.Questions {
		sel[i] = make(map[int]bool)
	}
	state.agent.question = &agentQuestionModal{
		Record:   q,
		Selected: sel,
		Other:    make(map[int]string),
	}
}

func (state model) handleAgentKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	aw, ok := state.agentWorkspace()
	if !ok {
		return state, nil
	}
	if state.agent.question != nil {
		return state.handleAgentQuestionKey(key, aw)
	}
	k := key.String()
	if state.agent.convListOpen {
		switch k {
		case "esc", "ctrl+l":
			state.agent.convListOpen = false
		case "up", "k":
			state.agent.convCursor = max(0, state.agent.convCursor-1)
		case "down", "j":
			state.agent.convCursor = min(max(0, len(state.agent.conversations)-1), state.agent.convCursor+1)
		case "enter":
			if state.agent.convCursor < len(state.agent.conversations) {
				id := state.agent.conversations[state.agent.convCursor].ID
				state.agent.convListOpen = false
				return state, state.loadAgentConversation(id)
			}
		case "ctrl+d":
			if state.agent.convCursor < len(state.agent.conversations) {
				id := state.agent.conversations[state.agent.convCursor].ID
				return state, state.command(func(ctx context.Context) tea.Msg {
					err := aw.DeleteConversation(ctx, id)
					return agentActionMsg{notice: "Conversation deleted", err: err}
				})
			}
		}
		return state, nil
	}

	switch k {
	case "ctrl+l":
		state.agent.convListOpen = true
		return state, nil
	case "ctrl+n":
		return state, state.command(func(ctx context.Context) tea.Msg {
			detail, err := aw.CreateConversation(ctx, "")
			return agentConvDetailMsg{detail: detail, err: err}
		})
	case "ctrl+p":
		if n := len(state.agent.catalog.Providers); n > 0 {
			state.agent.providerIdx = (state.agent.providerIdx + 1) % n
			state.agent.modelIdx = 0
			state.agent.effortIdx = 0
		}
		return state, nil
	case "ctrl+o":
		if prov, ok := state.currentAgentProvider(); ok && len(prov.Models) > 0 {
			state.agent.modelIdx = (state.agent.modelIdx + 1) % len(prov.Models)
		}
		return state, nil
	case "ctrl+e":
		if prov, ok := state.currentAgentProvider(); ok && len(prov.Efforts) > 0 {
			state.agent.effortIdx = (state.agent.effortIdx + 1) % len(prov.Efforts)
		}
		return state, nil
	case "ctrl+g":
		state.agent.modeIdx = (state.agent.modeIdx + 1) % len(agentModes)
		return state, nil
	case "ctrl+t":
		state.agent.showReasoning = !state.agent.showReasoning
		return state, nil
	case "ctrl+y":
		next := !state.agent.catalog.SmartMemory
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := aw.SetSmartMemory(ctx, next)
			if err != nil {
				return agentActionMsg{err: err}
			}
			return agentActionMsg{notice: "Smart memory: " + onOff(next)}
		})
	case "ctrl+a":
		if len(state.agent.catalog.PendingPlans) > 0 {
			planID := state.agent.catalog.PendingPlans[0].ID
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := aw.DecideBusApproval(ctx, planID, true)
				return agentActionMsg{notice: "Bus plan approved", err: err}
			})
		}
		return state, nil
	case "ctrl+r":
		if len(state.agent.catalog.PendingPlans) > 0 {
			planID := state.agent.catalog.PendingPlans[0].ID
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := aw.DecideBusApproval(ctx, planID, false)
				return agentActionMsg{notice: "Bus plan denied", err: err}
			})
		}
		return state, state.refreshAgentScreen()
	case "ctrl+x":
		if state.agent.active != nil {
			convID := state.agent.active.ID
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := aw.StopAgentTurn(ctx, convID)
				return agentActionMsg{notice: "Turn stop requested", err: err}
			})
		}
		return state, nil
	case "backspace":
		if r := []rune(state.agent.composer); len(r) > 0 {
			state.agent.composer = string(r[:len(r)-1])
		}
		return state, nil
	case "enter":
		text := strings.TrimSpace(state.agent.composer)
		if text == "" {
			return state, nil
		}
		// One turn at a time: a second stream would detach the running one.
		if state.agent.streaming {
			state.setResult(nil, "A turn is running. Ctrl+X stops it.")
			return state, nil
		}
		prov, _ := state.currentAgentProvider()
		convID := ""
		if state.agent.active != nil {
			convID = state.agent.active.ID
		}
		req := AgentTurnRequest{
			ConversationID: convID,
			Text:           text,
			Provider:       prov.ID,
			Model:          state.currentAgentModel(),
			Effort:         state.currentAgentEffort(),
			Mode:           state.currentAgentMode(),
		}
		state.agent.composer = ""
		ch := make(chan AgentStreamEvent, 32)
		state.agent.streamCh = ch
		state.agent.streaming = true
		startCmd := state.command(func(ctx context.Context) tea.Msg {
			defer close(ch)
			if req.ConversationID == "" {
				created, err := aw.CreateConversation(ctx, "")
				if err != nil {
					ch <- AgentStreamEvent{Done: true, Err: err.Error(), unsent: text}
					return nil
				}
				req.ConversationID = created.ID
			}
			started := false
			err := aw.StartAgentTurn(ctx, req, func(ev AgentStreamEvent) {
				started = true
				select {
				case ch <- ev:
				case <-ctx.Done():
				}
			})
			if err != nil {
				event := AgentStreamEvent{Done: true, Err: err.Error()}
				if !started {
					event.unsent = text
				}
				ch <- event
			}
			return nil
		})
		return state, tea.Batch(startCmd, waitAgentStreamCmd(ch))
	default:
		if key.Type == tea.KeyRunes || k == " " {
			state.agent.composer += string(key.Runes)
		}
		return state, nil
	}
}

func (state model) handleAgentQuestionKey(key tea.KeyMsg, aw AgentWorkspace) (tea.Model, tea.Cmd) {
	q := state.agent.question
	if q == nil || len(q.Record.Questions) == 0 {
		state.agent.question = nil
		return state, nil
	}
	spec := q.Record.Questions[clamp(q.QIdx, 0, len(q.Record.Questions)-1)]
	k := key.String()
	if q.Typing {
		switch k {
		case "esc", "enter":
			q.Typing = false
		case "backspace":
			if r := []rune(q.Other[q.QIdx]); len(r) > 0 {
				q.Other[q.QIdx] = string(r[:len(r)-1])
			}
		default:
			if key.Type == tea.KeyRunes || k == " " {
				q.Other[q.QIdx] += string(key.Runes)
			}
		}
		return state, nil
	}
	switch k {
	case "esc":
		state.agent.question = nil
		return state, nil
	case "up", "k":
		q.Cursor = max(0, q.Cursor-1)
	case "down", "j":
		q.Cursor = min(max(0, len(spec.Options)-1), q.Cursor+1)
	case " ":
		if spec.MultiSelect {
			q.Selected[q.QIdx][q.Cursor] = !q.Selected[q.QIdx][q.Cursor]
		} else {
			q.Selected[q.QIdx] = map[int]bool{q.Cursor: true}
		}
	case "o":
		q.Typing = true
	case "tab":
		if q.QIdx < len(q.Record.Questions)-1 {
			q.QIdx++
			q.Cursor = 0
		}
	case "enter":
		if q.QIdx < len(q.Record.Questions)-1 {
			q.QIdx++
			q.Cursor = 0
			return state, nil
		}
		answers := make(map[string][]string, len(q.Record.Questions))
		for i, item := range q.Record.Questions {
			keyName := item.ID
			if keyName == "" {
				keyName = item.Header
			}
			if keyName == "" {
				keyName = fmt.Sprintf("q%d", i)
			}
			var vals []string
			for oi, opt := range item.Options {
				if q.Selected[i][oi] {
					vals = append(vals, opt.Label)
				}
			}
			if other := strings.TrimSpace(q.Other[i]); other != "" {
				if item.MultiSelect {
					vals = append(vals, other)
				} else {
					vals = []string{other}
				}
			}
			if len(vals) == 0 && len(item.Options) > 0 && !item.MultiSelect {
				vals = []string{item.Options[0].Label}
			}
			answers[keyName] = vals
		}
		req := AgentQuestionAnswer{
			ConversationID: q.Record.ConversationID,
			QuestionID:     q.Record.QuestionID,
			Answers:        answers,
		}
		state.agent.question = nil
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := aw.AnswerAgentQuestion(ctx, req)
			return agentActionMsg{notice: "Question answered", err: err}
		})
	}
	return state, nil
}

func (state model) agentView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	if !state.hasAgentWorkspace() {
		return box(dim.Render(consoletext.Line("Agent workspace unavailable in this host.", innerWidth)), width, height)
	}
	if state.agent.question != nil {
		return state.agentQuestionView(width, height)
	}
	if state.agent.convListOpen {
		return state.agentConvListView(width, height)
	}
	provName := "auto"
	if p, ok := state.currentAgentProvider(); ok {
		provName = emptyAs(p.Name, p.ID)
	}
	header := fmt.Sprintf("AGENT  %s · %s · %s · %s · mem:%s",
		provName,
		emptyAs(state.currentAgentModel(), "default"),
		emptyAs(state.currentAgentEffort(), "default"),
		state.currentAgentMode(),
		onOff(state.agent.catalog.SmartMemory),
	)
	lines := []string{cyan.Render(consoletext.Line(header, innerWidth))}
	if len(state.agent.catalog.PendingPlans) > 0 {
		plan := state.agent.catalog.PendingPlans[0]
		lines = append(lines, warning.Render(consoletext.Line("APPROVAL: "+emptyAs(plan.Summary, plan.ID)+"  [Ctrl+A allow · Ctrl+R deny]", innerWidth)))
	}
	lines = append(lines, dim.Render(strings.Repeat("─", innerWidth)))

	bodyLines := []string{}
	if state.agent.active == nil || len(state.agent.active.Turns) == 0 {
		bodyLines = append(bodyLines, dim.Render(consoletext.Line("Start typing and press Enter to talk with the agent.", innerWidth)))
	} else {
		if len(state.agent.active.Plan) > 0 {
			parts := make([]string, 0, len(state.agent.active.Plan))
			for _, step := range state.agent.active.Plan {
				mark := "[ ]"
				if step.Status == "completed" {
					mark = "[x]"
				} else if step.Status == "in_progress" {
					mark = "[>]"
				}
				parts = append(parts, mark+" "+step.Text)
			}
			bodyLines = append(bodyLines, running.Render(consoletext.Line("Plan: "+strings.Join(parts, "  "), innerWidth)))
		}
		for _, turn := range state.agent.active.Turns {
			if turn.UserText != "" {
				bodyLines = append(bodyLines, selected.Render(consoletext.Line("You: "+turn.UserText, innerWidth)))
			}
			if state.agent.showReasoning && turn.Reasoning != "" {
				bodyLines = append(bodyLines, dim.Render(consoletext.Line("[thinking] "+turn.Reasoning, innerWidth)))
			}
			for _, step := range turn.Steps {
				bodyLines = append(bodyLines, dim.Render(consoletext.Line(fmt.Sprintf("  [%s] %s %s", step.Status, step.Name, step.Detail), innerWidth)))
			}
			if turn.Output != "" {
				for _, line := range strings.Split(turn.Output, "\n") {
					bodyLines = append(bodyLines, consoletext.Line(line, innerWidth))
				}
			}
			if turn.Error != "" {
				bodyLines = append(bodyLines, failed.Render(consoletext.Line("ERR: "+turn.Error, innerWidth)))
			}
		}
	}

	reserved := len(lines) + 2
	maxBody := max(1, innerHeight-reserved)
	if len(bodyLines) > maxBody {
		bodyLines = bodyLines[len(bodyLines)-maxBody:]
	}
	lines = append(lines, bodyLines...)
	for len(lines) < innerHeight-2 {
		lines = append(lines, "")
	}
	lines = append(lines, dim.Render(strings.Repeat("─", innerWidth)))
	prompt := "> " + state.agent.composer + "█"
	if state.agent.streaming {
		prompt = state.spin() + " " + prompt
	}
	lines = append(lines, fitStyledLine(consoletext.Line(prompt, innerWidth), innerWidth))
	return box(fill(lines, innerHeight), width, height)
}

func (state model) agentConvListView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	lines := []string{magenta.Render("CONVERSATIONS"), dim.Render("↑↓ select · Enter open · Ctrl+D delete · Esc back"), ""}
	if len(state.agent.conversations) == 0 {
		lines = append(lines, dim.Render("No conversations yet. Press Ctrl+N to start one."))
	}
	for i, c := range state.agent.conversations {
		mark, st := "  ", dim
		if i == state.agent.convCursor {
			mark, st = "> ", selected
		}
		line := fmt.Sprintf("%s%-28s %-12s %s", mark, emptyAs(c.Title, c.ID), emptyAs(c.Provider, "auto"), c.State)
		lines = append(lines, st.Render(consoletext.Line(line, innerWidth)))
	}
	return box(fill(lines, innerHeight), width, height)
}

func (state model) agentQuestionView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	q := state.agent.question
	spec := q.Record.Questions[clamp(q.QIdx, 0, len(q.Record.Questions)-1)]
	lines := []string{
		cyan.Render(consoletext.Line(fmt.Sprintf("QUESTION %d/%d", q.QIdx+1, len(q.Record.Questions)), innerWidth)),
		consoletext.Line(spec.Question, innerWidth),
		"",
	}
	for i, opt := range spec.Options {
		cur := " "
		if i == q.Cursor {
			cur = ">"
		}
		mark := "( )"
		if spec.MultiSelect {
			mark = "[ ]"
			if q.Selected[q.QIdx][i] {
				mark = "[x]"
			}
		} else if q.Selected[q.QIdx][i] {
			mark = "(o)"
		}
		lines = append(lines, consoletext.Line(fmt.Sprintf("%s %s %s", cur, mark, opt.Label), innerWidth))
	}
	if other := q.Other[q.QIdx]; other != "" || q.Typing {
		lines = append(lines, "", consoletext.Line("Other: "+other+"█", innerWidth))
	}
	lines = append(lines, "", help.Render(consoletext.Line("↑↓ move · Space toggle · o custom · Tab next · Enter submit · Esc skip", innerWidth)))
	return box(fill(lines, innerHeight), width, height)
}

func (state model) startAndOpenModuleConsole(name string) tea.Cmd {
	engine := state.engine
	cw, hasCW := state.managementWorkspace()
	return state.command(func(ctx context.Context) tea.Msg {
		if hasCW {
			if err := cw.ControlModule(ctx, name, "start"); err != nil {
				return moduleConsoleReadyMsg{module: name, err: err}
			}
		} else if engine != nil {
			if err := engine.StartModule(name); err != nil {
				return moduleConsoleReadyMsg{module: name, err: err}
			}
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if engine != nil {
				for _, m := range engine.ListModules() {
					if m.Name == name && m.Status == "running" {
						return moduleConsoleReadyMsg{module: name}
					}
				}
			}
			select {
			case <-ctx.Done():
				return moduleConsoleReadyMsg{module: name, err: ctx.Err()}
			case <-time.After(150 * time.Millisecond):
			}
		}
		return moduleConsoleReadyMsg{module: name, err: fmt.Errorf("module %s did not reach running state in time", name)}
	})
}

var _ = lipgloss.RoundedBorder

type mcpSettingsRow struct {
	label     string
	current   string
	inputKind inputKind
	toggle    func(MCPSettingsSnapshot) MCPSettingsPatch
}

func mcpSettingsRows(s MCPSettingsSnapshot) []mcpSettingsRow {
	return []mcpSettingsRow{
		{label: "MCP port (0=off)", current: fmt.Sprint(s.MCPPort), inputKind: inputMCPPort},
		{label: "MCP read", current: onOff(s.Read), toggle: func(cur MCPSettingsSnapshot) MCPSettingsPatch { v := !cur.Read; return MCPSettingsPatch{Read: &v} }},
		{label: "MCP development", current: onOff(s.Development), toggle: func(cur MCPSettingsSnapshot) MCPSettingsPatch { v := !cur.Development; return MCPSettingsPatch{Development: &v} }},
		{label: "MCP app_api", current: onOff(s.AppAPI), toggle: func(cur MCPSettingsSnapshot) MCPSettingsPatch { v := !cur.AppAPI; return MCPSettingsPatch{AppAPI: &v} }},
		{label: "MCP app_ui", current: onOff(s.AppUI), toggle: func(cur MCPSettingsSnapshot) MCPSettingsPatch { v := !cur.AppUI; return MCPSettingsPatch{AppUI: &v} }},
		{label: "MCP install", current: onOff(s.Install), toggle: func(cur MCPSettingsSnapshot) MCPSettingsPatch { v := !cur.Install; return MCPSettingsPatch{Install: &v} }},
		{label: "MCP main_agent", current: onOff(s.MainAgent), toggle: func(cur MCPSettingsSnapshot) MCPSettingsPatch { v := !cur.MainAgent; return MCPSettingsPatch{MainAgent: &v} }},
		{label: "MCP host_control", current: onOff(s.HostControl), toggle: func(cur MCPSettingsSnapshot) MCPSettingsPatch { v := !cur.HostControl; return MCPSettingsPatch{HostControl: &v} }},
		{label: "MCP maintenance", current: onOff(s.Maintenance), toggle: func(cur MCPSettingsSnapshot) MCPSettingsPatch { v := !cur.Maintenance; return MCPSettingsPatch{Maintenance: &v} }},
		{label: "Debug port (0=off)", current: fmt.Sprint(s.DebugPort), inputKind: inputDebugPort},
	}
}
