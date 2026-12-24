// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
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
	composer      inputState
	scroll        int // lines above the end of the conversation
	routed        bool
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

func (state model) versionPruneWorkspace() (VersionPruneWorkspace, bool) {
	w, ok := state.options.Workspace.(VersionPruneWorkspace)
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

// currentAgentEffort is empty while the operator leaves the effort to the model.
func (state model) currentAgentEffort() string {
	prov, ok := state.currentAgentProvider()
	if !ok || state.agent.effortIdx <= 0 || state.agent.effortIdx > len(prov.Efforts) {
		return ""
	}
	return prov.Efforts[state.agent.effortIdx-1]
}

// followRoute takes the provider, model and effort of a conversation, so that
// it goes on with what it was held with. An unknown provider changes nothing.
func (state *model) followRoute(provider, modelName, effort string) bool {
	for index, option := range state.agent.catalog.Providers {
		if option.ID != provider {
			continue
		}
		state.agent.providerIdx = index
		state.agent.modelIdx = max(0, slices.Index(option.Models, emptyAs(modelName, option.DefaultModel)))
		state.agent.effortIdx = slices.Index(option.Efforts, effort) + 1
		return true
	}
	return false
}

// settleRoute chooses the first route once: that of the open conversation,
// then of the newest one, then the first provider with a model that can chat.
func (state *model) settleRoute() {
	if state.agent.routed || len(state.agent.catalog.Providers) == 0 {
		return
	}
	if active := state.agent.active; active != nil && state.followRoute(active.Provider, active.Model, active.Effort) {
		state.agent.routed = true
		return
	}
	for _, item := range state.agent.conversations {
		if state.followRoute(item.Provider, item.Model, item.Effort) {
			state.agent.routed = true
			return
		}
	}
	for _, option := range state.agent.catalog.Providers {
		if !option.Hidden && (option.DefaultModel != "" || len(option.Models) == 0) {
			state.followRoute(option.ID, option.DefaultModel, "")
			return
		}
	}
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
				state.agent.convListOpen, state.agent.routed, state.agent.scroll = false, false, 0
				return state, state.loadAgentConversation(id)
			}
		case "ctrl+d":
			if state.agent.convCursor < len(state.agent.conversations) {
				id := state.agent.conversations[state.agent.convCursor].ID
				return state, state.command(func(ctx context.Context) tea.Msg {
					err := aw.DeleteConversation(ctx, id)
					return agentActionMsg{notice: state.t("Conversation deleted"), err: err}
				})
			}
		}
		return state, nil
	}

	switch k {
	case "ctrl+l":
		state.agent.convListOpen = true
		return state, nil
	case "esc":
		return state.openScreen(screenModules)
	case "up", "pgup":
		state.agent.scroll += scrollStep(k)
		return state, nil
	case "down", "pgdown":
		state.agent.scroll = max(0, state.agent.scroll-scrollStep(k))
		return state, nil
	case "ctrl+n":
		state.agent.scroll = 0
		return state, state.command(func(ctx context.Context) tea.Msg {
			detail, err := aw.CreateConversation(ctx, "")
			return agentConvDetailMsg{detail: detail, err: err}
		})
	case "ctrl+p":
		if n := len(state.agent.catalog.Providers); n > 0 {
			for step := 1; step < n; step++ {
				if next := state.agent.catalog.Providers[(state.agent.providerIdx+step)%n]; !next.Hidden {
					state.followRoute(next.ID, next.DefaultModel, "")
					state.agent.routed = true
					break
				}
			}
		}
		return state, nil
	case "ctrl+o":
		if prov, ok := state.currentAgentProvider(); ok && len(prov.Models) > 0 {
			state.agent.modelIdx = (state.agent.modelIdx + 1) % len(prov.Models)
			state.agent.routed = true
		}
		return state, nil
	case "ctrl+e":
		if prov, ok := state.currentAgentProvider(); ok && len(prov.Efforts) > 0 {
			state.agent.effortIdx = (state.agent.effortIdx + 1) % (len(prov.Efforts) + 1)
			state.agent.routed = true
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
			return agentActionMsg{notice: state.t("Smart Memory: %s", state.onOff(next))}
		})
	case "ctrl+a":
		if len(state.agent.catalog.PendingPlans) > 0 {
			planID := state.agent.catalog.PendingPlans[0].ID
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := aw.DecideBusApproval(ctx, planID, true)
				return agentActionMsg{notice: state.t("Allowed"), err: err}
			})
		}
		return state, nil
	case "ctrl+r":
		if len(state.agent.catalog.PendingPlans) > 0 {
			planID := state.agent.catalog.PendingPlans[0].ID
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := aw.DecideBusApproval(ctx, planID, false)
				return agentActionMsg{notice: state.t("Refused"), err: err}
			})
		}
		return state, state.refreshAgentScreen()
	case "ctrl+x":
		if state.agent.active != nil {
			convID := state.agent.active.ID
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := aw.StopAgentTurn(ctx, convID)
				return agentActionMsg{notice: state.t("Stopping the turn"), err: err}
			})
		}
		return state, nil
	case "ctrl+j", "alt+enter":
		state.agent.composer.insert([]rune{'\n'})
		return state, nil
	case "enter":
		text := strings.TrimSpace(string(state.agent.composer.value))
		if text == "" {
			return state, nil
		}
		// One turn at a time: a second stream would detach the running one.
		if state.agent.streaming {
			state.setResult(nil, state.t("A turn is running. Ctrl+X stops it."))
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
		state.agent.composer, state.agent.scroll = inputState{}, 0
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
	case "tab":
		return state, nil
	default:
		state.agent.composer.multiline = true
		if !state.agent.composer.edit(key) {
			state.setResult(nil, state.t("The text is limited to 1 MiB"))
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
			q.Other[q.QIdx] += strings.ReplaceAll(typedText(key), "\n", " ")
		}
		return state, nil
	}
	switch commandKey(key).String() {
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
			return agentActionMsg{notice: state.t("Answer sent"), err: err}
		})
	}
	return state, nil
}

func scrollStep(key string) int {
	if strings.HasPrefix(key, "pg") {
		return 10
	}
	return 1
}

func (state model) agentView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	if !state.hasAgentWorkspace() {
		return box(dim.Render(consoletext.Line(state.t("This host has no agent."), innerWidth)), width, height)
	}
	if state.agent.question != nil {
		return state.agentQuestionView(width, height)
	}
	if state.agent.convListOpen {
		return state.agentConvListView(width, height)
	}
	provName := state.t("no provider")
	if p, ok := state.currentAgentProvider(); ok {
		provName = emptyAs(p.Name, p.ID)
	}
	route := []string{provName, emptyAs(state.currentAgentModel(), state.t("the provider's own model"))}
	if effort := state.currentAgentEffort(); effort != "" {
		route = append(route, effort)
	}
	route = append(route, state.t(state.currentAgentMode()))
	if state.agent.catalog.SmartMemory {
		route = append(route, "Smart Memory")
	}
	lines := []string{cyan.Render(consoletext.Line(strings.Join(route, " · "), innerWidth))}
	if len(state.agent.catalog.PendingPlans) > 0 {
		plan := state.agent.catalog.PendingPlans[0]
		lines = append(lines, warning.Render(consoletext.Line(state.t("Asks for permission: %s · Ctrl+A allow · Ctrl+R refuse", emptyAs(plan.Summary, plan.ID)), innerWidth)))
	}
	lines = append(lines, dim.Render(strings.Repeat("─", innerWidth)))

	prompt := "> "
	if state.agent.streaming {
		prompt = state.spin() + " " + prompt
	}
	composer := renderInputContents(state.agent.composer, innerWidth-cellWidth(prompt), max(1, min(5, innerHeight/3)))
	for index := range composer {
		composer[index] = prompt + composer[index]
		prompt = strings.Repeat(" ", cellWidth(prompt))
	}
	body := state.transcriptLines(innerWidth)
	room := max(1, innerHeight-len(lines)-len(composer)-1)
	scroll := clamp(state.agent.scroll, 0, max(0, len(body)-room))
	end := len(body) - scroll
	lines = append(lines, body[max(0, end-room):end]...)
	for len(lines) < innerHeight-len(composer)-1 {
		lines = append(lines, "")
	}
	rule := strings.Repeat("─", innerWidth)
	if scroll > 0 {
		rule = padRule(state.t("lines below: %d", scroll), innerWidth)
	}
	lines = append(append(lines, dim.Render(rule)), composer...)
	return box(fill(lines, innerHeight), width, height)
}

func padRule(text string, width int) string {
	text = "─ " + text + " "
	return consoletext.Line(text+strings.Repeat("─", max(0, width-cellWidth(text))), width)
}

func (state model) transcriptLines(width int) []string {
	if state.agent.active == nil || len(state.agent.active.Turns) == 0 {
		return styledLines(dim, consoletext.Words(state.t("Write a message and press Enter. Esc returns to the Library, F1 shows all keys."), width))
	}
	lines := []string{}
	for _, turn := range state.agent.active.Turns {
		if turn.UserText != "" {
			lines = append(lines, styledLines(selected, consoletext.Words(state.t("You:")+" "+turn.UserText, width))...)
		}
		if state.agent.showReasoning && turn.Reasoning != "" {
			lines = append(lines, styledLines(dim, consoletext.Words(turn.Reasoning, width))...)
		}
		for _, step := range turn.Steps {
			lines = append(lines, dim.Render(consoletext.Line(fmt.Sprintf("  %s %s  %s", stepMark(step.Status), step.Name, step.Detail), width)))
		}
		if turn.Output != "" {
			lines = append(lines, consoletext.Words(turn.Output, width)...)
		}
		if turn.Error != "" {
			lines = append(lines, styledLines(failed, consoletext.Words(state.t("ERROR")+": "+turn.Error, width))...)
		}
		lines = append(lines, "")
	}
	for _, step := range state.agent.active.Plan {
		lines = append(lines, running.Render(consoletext.Line(stepMark(step.Status)+" "+step.Text, width)))
	}
	return lines
}

func stepMark(status string) string {
	switch status {
	case "completed", "succeeded", "done", "ok":
		return "✓"
	case "in_progress", "running", "started":
		return "›"
	case "failed", "error", "cancelled", "uncertain":
		return "×"
	}
	return "·"
}

func (state model) agentConvListView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	lines := []string{cyan.Render(consoletext.Line(state.t("Conversations"), innerWidth)), ""}
	rows := []string{}
	if len(state.agent.conversations) == 0 {
		rows = append(rows, dim.Render(consoletext.Line(state.t("There are no conversations yet."), innerWidth)))
	}
	titleWidth := clamp(innerWidth-30, 12, 60)
	for i, c := range state.agent.conversations {
		mark, st := "  ", dim
		if i == state.agent.convCursor {
			mark, st = "> ", selected
		}
		rows = append(rows, st.Render(consoletext.Line(mark+columns(column{emptyAs(c.Title, c.ID), titleWidth}, column{c.Provider, 0}), innerWidth)))
	}
	lines = append(lines, window(rows, state.agent.convCursor, innerHeight-4)...)
	return box(withHint(lines, state.t("↑↓ select · Enter open · Ctrl+D delete · Esc back"), innerWidth, innerHeight), width, height)
}

func (state model) agentQuestionView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	q := state.agent.question
	spec := q.Record.Questions[clamp(q.QIdx, 0, len(q.Record.Questions)-1)]
	lines := []string{cyan.Render(consoletext.Line(state.t("Question %d of %d", q.QIdx+1, len(q.Record.Questions)), innerWidth))}
	lines = append(append(lines, firstLines(spec.Question, innerWidth, max(1, innerHeight/3))...), "")
	rows, chosen := []string{}, 0
	for i, opt := range spec.Options {
		cur, style := " ", value
		if i == q.Cursor {
			cur, style, chosen = ">", selected, len(rows)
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
		rows = append(rows, style.Render(consoletext.Line(fmt.Sprintf("%s %s %s", cur, mark, opt.Label), innerWidth)))
		if i == q.Cursor && opt.Description != "" {
			rows = append(rows, styledLines(dim, indented(indented(firstLines(opt.Description, max(1, innerWidth-6), 2))))...)
		}
	}
	if other := q.Other[q.QIdx]; other != "" || q.Typing {
		rows = append(rows, "", consoletext.Line(state.t("Own answer: %s", other)+"█", innerWidth))
		if q.Typing {
			chosen = len(rows) - 1
		}
	}
	lines = append(lines, window(rows, chosen, innerHeight-len(lines)-2)...)
	return box(withHint(lines, state.t("↑↓ move · Space choose · O own answer · Tab next · Enter send · Esc later"), innerWidth, innerHeight), width, height)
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
		return moduleConsoleReadyMsg{module: name, err: errors.New(state.t("%s did not start in time", state.title(name)))}
	})
}

type mcpSettingsRow struct {
	label     string
	detail    string
	current   string
	inputKind inputKind
	toggle    func(MCPSettingsSnapshot) MCPSettingsPatch
}

func mcpSettingsRows(s MCPSettingsSnapshot, language string) []mcpSettingsRow {
	text := func(english string) string { return terminalText(language, english) }
	group := func(label, detail string, enabled bool, patch func(*bool) MCPSettingsPatch) mcpSettingsRow {
		next := !enabled
		return mcpSettingsRow{
			label: text(label), detail: text(detail), current: model{language: language}.onOff(enabled),
			toggle: func(MCPSettingsSnapshot) MCPSettingsPatch { return patch(&next) },
		}
	}
	return []mcpSettingsRow{
		{label: text("MCP port, 0 to switch off"), detail: text("Where other programs and agents reach Multidex."), current: fmt.Sprint(s.MCPPort), inputKind: inputMCPPort},
		group("Read", "Instructions, the list of modules and their state.", s.Read, func(v *bool) MCPSettingsPatch { return MCPSettingsPatch{Read: v} }),
		group("Build modules", "Private workspaces, sources and builds.", s.Development, func(v *bool) MCPSettingsPatch { return MCPSettingsPatch{Development: v} }),
		group("Call modules", "The functions that modules declare.", s.AppAPI, func(v *bool) MCPSettingsPatch { return MCPSettingsPatch{AppAPI: v} }),
		group("See and use windows", "Reads and clicks in the open interface.", s.AppUI, func(v *bool) MCPSettingsPatch { return MCPSettingsPatch{AppUI: v} }),
		group("Install modules", "Installs and updates modules.", s.Install, func(v *bool) MCPSettingsPatch { return MCPSettingsPatch{Install: v} }),
		group("Main agent", "Gives tasks to the main agent.", s.MainAgent, func(v *bool) MCPSettingsPatch { return MCPSettingsPatch{MainAgent: v} }),
		group("Control the host", "Starts, stops and configures modules.", s.HostControl, func(v *bool) MCPSettingsPatch { return MCPSettingsPatch{HostControl: v} }),
		group("Maintenance", "Settings, updates and stopping Multidex.", s.Maintenance, func(v *bool) MCPSettingsPatch { return MCPSettingsPatch{Maintenance: v} }),
		{label: text("Debug port, 0 to switch off"), detail: text("Diagnostics for developers of modules."), current: fmt.Sprint(s.DebugPort), inputKind: inputDebugPort},
	}
}
