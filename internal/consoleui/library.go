// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/consoletext"
)

type summariesMsg struct {
	items map[string]ModuleSummary
	err   error
}

// title is the name people know a module by; its alias when there is none.
func (state model) title(alias string) string {
	if title := strings.TrimSpace(state.summaries[alias].Title); title != "" {
		return title
	}
	return alias
}

func moduleActive(status string) bool {
	return status == "running" || status == "starting" || status == "stopping"
}

// orderLibrary puts running modules first, each part by title. The order is
// settled when the Library opens: a row never moves under the operator's hands.
func (state *model) orderLibrary() {
	sorted := slices.Clone(state.modules)
	slices.SortStableFunc(sorted, func(a, b server.ModuleInfo) int {
		if x, y := moduleActive(a.Status), moduleActive(b.Status); x != y {
			if x {
				return -1
			}
			return 1
		}
		return cmp.Compare(strings.ToLower(state.title(a.Name)), strings.ToLower(state.title(b.Name)))
	})
	state.order = make(map[string]int, len(sorted))
	for index, module := range sorted {
		state.order[module.Name] = index
	}
	state.replaceModules(state.modules)
}

// inOrder keeps the settled order; next is not changed.
func (state *model) inOrder(next []server.ModuleInfo) []server.ModuleInfo {
	if state.order == nil {
		return next
	}
	sorted := slices.Clone(next)
	slices.SortStableFunc(sorted, func(a, b server.ModuleInfo) int {
		return cmp.Compare(state.rank(a.Name), state.rank(b.Name))
	})
	return sorted
}

// rank of a module that appeared since the order was settled is last.
func (state *model) rank(alias string) int {
	if rank, known := state.order[alias]; known {
		return rank
	}
	return len(state.order)
}

func (state model) actionsWorkspace() (ModuleActionsWorkspace, bool) {
	workspace, ok := state.options.Workspace.(ModuleActionsWorkspace)
	return workspace, ok
}

func (state model) refreshSummaries() tea.Cmd {
	workspace, ok := state.actionsWorkspace()
	if !ok {
		return nil
	}
	return state.command(func(ctx context.Context) tea.Msg {
		items, err := workspace.ModuleSummaries(ctx)
		return summariesMsg{items: items, err: err}
	})
}

// missingSummaries reports a module nobody described yet.
func (state model) missingSummaries() bool {
	if state.summaries == nil {
		return false
	}
	for _, module := range state.modules {
		if _, known := state.summaries[module.Name]; !known {
			return true
		}
	}
	return false
}

func (state model) overview(module server.ModuleInfo, width, height int) string {
	summary := state.summaries[module.Name]
	status, style := state.statusText(module)
	lines := []string{style.Render(consoletext.Line(status, width))}
	if title := state.title(module.Name); title != module.Name {
		lines[0] = selected.Render(consoletext.Line(title, max(1, width-20))) + "  " + style.Render(status)
	}
	if text := strings.TrimSpace(summary.Description); text != "" {
		lines = append(lines, "")
		for _, line := range firstLines(text, width, 3) {
			lines = append(lines, value.Render(line))
		}
	}
	lines = append(lines, "")
	add := func(label, text string) {
		if strings.TrimSpace(text) != "" {
			lines = append(lines, row(state.t(label), text, width))
		}
	}
	add("Name", module.Name)
	add("Type", state.t(moduleTypeLabel(summary.Type)))
	add("Version", emptyAs(module.Version, summary.Version))
	add("Built", localTime(summary.BuiltAt))
	add("Installed", localTime(summary.InstalledAt))
	add("Autostart", state.onOff(module.Autostart))
	if module.Port > 0 {
		add("Port", fmt.Sprint(module.Port))
	}
	if module.StartTime != nil && module.Status == "running" {
		add("Uptime", formatDuration(time.Since(*module.StartTime)))
	}
	if module.LastError != "" {
		lines = append(lines, "")
		for _, line := range firstLines(module.LastError, width, 4) {
			lines = append(lines, failed.Render(line))
		}
	}
	lines = append(lines, "")
	for _, hint := range state.overviewHints(module, summary) {
		lines = append(lines, dim.Render(consoletext.Line(hint, width)))
	}
	return fill(lines, height)
}

func (state model) overviewHints(module server.ModuleInfo, summary ModuleSummary) []string {
	hints := []string{}
	if moduleInteractive(module) {
		hints = append(hints, state.t("Enter opens the module's own terminal interface."))
	}
	if summary.Actions > 0 {
		hints = append(hints, state.t("Functions you can run here: %d. They are under Actions.", summary.Actions))
	}
	if len(hints) == 0 {
		hints = append(hints, state.t("This module works in its own window; the terminal starts, stops and configures it."))
	}
	return hints
}

func (state model) statusText(module server.ModuleInfo) (string, lipgloss.Style) {
	if busy, waits := state.busy[module.Name]; waits {
		return state.spin() + " " + state.t(busyLabel(busy.action)), warning
	}
	switch module.Status {
	case "running":
		return "● " + state.t("running"), running
	case "starting", "stopping":
		return "◌ " + state.t(module.Status), warning
	case "error":
		return "× " + state.t("error"), failed
	}
	return "○ " + state.t("stopped"), dim
}

func busyLabel(action string) string {
	switch action {
	case "start":
		return "starting"
	case "stop":
		return "stopping"
	}
	return "working"
}

func moduleTypeLabel(kind string) string {
	switch kind {
	case "tool":
		return "Tool"
	case "skill":
		return "Skill"
	case "":
		return ""
	}
	return "App"
}

// firstLines wraps text and keeps at most limit lines of it.
func firstLines(text string, width, limit int) []string {
	lines := consoletext.Words(strings.TrimSpace(text), width)
	if len(lines) > limit {
		lines = append(lines[:limit-1:limit-1], consoletext.Line(lines[limit-1]+"…", width))
	}
	return lines
}

// localTime shows a stored UTC time by the clock of this computer.
func localTime(stamp string) string {
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return ""
	}
	return at.Local().Format("2006-01-02 15:04")
}
