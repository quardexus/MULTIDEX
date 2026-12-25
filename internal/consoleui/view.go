// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/consoletext"
)

func (state model) View() string { //nolint:gocyclo
	if state.quitting {
		return ""
	}
	if state.width <= 0 || state.height <= 0 {
		return state.t("Starting…")
	}
	if state.phase == phaseLoading || state.phase == phaseInterface || state.phase == phaseFailed {
		return state.loadingView()
	}
	if state.input != nil || state.providerForm != nil {
		return state.inputView()
	}
	if state.confirm != nil {
		return state.confirmView()
	}
	if state.choice != nil {
		return state.choiceView()
	}
	header := state.header()
	footer := state.footer()
	bodyHeight := max(1, state.height-2)
	if state.helpOpen {
		return joinScreen(state.width, state.height, header, state.helpView(state.width, bodyHeight), footer)
	}
	var body string
	switch state.screen {
	case screenAgent:
		body = state.agentView(state.width, bodyHeight)
	case screenProviders:
		body = state.providersView(state.width, bodyHeight)
	case screenSharing:
		body = state.sharingView(state.width, bodyHeight)
	case screenSettings:
		body = state.settingsView(state.width, bodyHeight)
	default:
		body = state.modulesView(state.width, bodyHeight)
	}
	return joinScreen(state.width, state.height, header, body, footer)
}

type screenEntry struct {
	screen int
	label  string
}

// screens lists what this host offers, in the order of the number keys.
func (state model) screens() []screenEntry {
	entries := []screenEntry{{screenModules, "Library"}}
	if state.options.Workspace == nil {
		return entries
	}
	if state.hasAgentWorkspace() {
		entries = append(entries, screenEntry{screenAgent, "Agent"})
	}
	return append(entries, screenEntry{screenProviders, "Providers"}, screenEntry{screenSharing, "Sharing"}, screenEntry{screenSettings, "Settings"})
}

func (state model) header() string {
	runningCount := 0
	for _, module := range state.modules {
		if module.Status == "running" {
			runningCount++
		}
	}
	version := ""
	if state.options.Version != "" {
		version = " " + state.options.Version
	}
	brand := " ◆ " + strings.ToUpper(state.options.Title)
	full := brand + version + "  ·  " + state.t("%d/%d running", runningCount, len(state.modules))
	for _, navigation := range []string{state.navigation("[%d %s]"), state.navigation("%d %s")} {
		for _, left := range []string{full, brand + version, brand} {
			if room := state.width - ansi.StringWidth(left) - ansi.StringWidth(navigation); room >= 2 {
				return cyan.Render(left) + strings.Repeat(" ", room) + navigation
			}
		}
	}
	return cyan.Render(consoletext.Line(full, state.width))
}

// navigation names the screens; the open one is in brackets in every format.
func (state model) navigation(format string) string {
	labels := []string{}
	for index, entry := range state.screens() {
		if entry.screen == state.screen {
			labels = append(labels, activeTab.Render(fmt.Sprintf("[%d %s]", index+1, state.t(entry.label))))
		} else {
			labels = append(labels, dim.Render(fmt.Sprintf(format, index+1, state.t(entry.label))))
		}
	}
	return strings.Join(labels, " ")
}

// footer shows as many keys as the line holds; all of them are in the help.
func (state model) footer() string {
	if state.lastError != "" {
		return failed.Render(consoletext.Line(" "+state.t("ERROR")+" · "+state.lastError, state.width))
	}
	if state.notice != "" {
		return running.Render(consoletext.Line(" "+state.notice, state.width))
	}
	if state.helpOpen {
		return help.Render(consoletext.Line(" "+state.t("Any key closes the help"), state.width))
	}
	last := " · " + state.t("? all keys") + " · " + state.t("q quit")
	if state.screen == screenAgent {
		last = " · " + state.t("F1 all keys") + " · " + state.t("Ctrl+C quit")
	}
	line := ""
	if state.installing != "" {
		line = " · " + state.spin() + " " + state.t("Installing %s", short(state.installing))
	}
	for _, item := range state.keyList() {
		if !item.short {
			continue
		}
		next := line + " · " + item.key + " " + item.text
		if ansi.StringWidth(next)+ansi.StringWidth(last) > state.width {
			break
		}
		line = next
	}
	return help.Render(consoletext.Line(" "+strings.TrimPrefix(line+last, " · "), state.width))
}

func (state model) modulesView(width, height int) string {
	if width < 58 || height < 10 {
		return state.compactModules(width, height)
	}
	leftWidth := clamp(width*32/100, 24, 38)
	if width-leftWidth < 30 {
		leftWidth = width - 30
	}
	left := state.left(leftWidth, height)
	right := state.right(width-leftWidth, height)
	return lipgloss.JoinHorizontal(lipgloss.Top, left, right)
}

func (state model) tabBody(module server.ModuleInfo, width, height int) string {
	switch state.tab {
	case tabActions:
		return state.actionsView(module.Name, width, height)
	case tabLogs:
		return state.logs(module, width, height)
	case tabDetails:
		return state.details(module, width, height)
	case tabConfig:
		return state.moduleConfigView(module, width, height)
	case tabGroup:
		return state.moduleGroupView(module, width, height)
	case tabVersions:
		return state.moduleVersionsView(module, width, height)
	case tabPermissions:
		return state.modulePermissionsView(module, width, height)
	}
	return state.overview(module, width, height)
}

func (state model) compactModules(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	current, ok := state.current()
	if !ok {
		return box(dim.Render(consoletext.Line(state.emptyLibrary(), innerWidth)), width, height)
	}
	if state.tab != tabOverview && innerHeight >= 2 {
		return box(state.tabBody(current, innerWidth, innerHeight), width, height)
	}
	status, _ := state.statusText(current)
	lines := []string{
		selected.Render(consoletext.Line(state.title(current.Name)+"  "+status, innerWidth)),
		dim.Render(consoletext.Line(state.t("Module %d of %d", state.selected+1, len(state.visibleModules())), innerWidth)),
	}
	if innerHeight > 3 {
		lines = append(lines, "", consoletext.Line(emptyAs(current.LastError, state.summaries[current.Name].Description), innerWidth))
	}
	return box(strings.Join(lines, "\n"), width, height)
}

func (state model) emptyLibrary() string {
	if state.moduleFilter != "" {
		return state.t("Nothing matches “%s”", state.moduleFilter)
	}
	return state.t("The Library is empty")
}

func (state model) left(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	items := state.visibleModules()
	start := 0
	if len(items) > innerHeight {
		start = clamp(state.selected-innerHeight/2, 0, len(items)-innerHeight)
	}
	end := min(len(items), start+innerHeight)
	lines := make([]string, 0, innerHeight)
	for index := start; index < end; index++ {
		module := items[index]
		marker, style := "  ", value
		if !moduleActive(module.Status) {
			style = dim
		}
		if index == state.selected {
			marker, style = "> ", selected
		}
		status, statusStyle := state.statusText(module)
		sign, _ := ansi.Truncate(status, 1, ""), 0
		cli := "   "
		if moduleInteractive(module) {
			cli = cyan.Render("CLI")
		}
		nameWidth := max(1, innerWidth-8)
		name := padCells(consoletext.Line(state.title(module.Name), nameWidth), nameWidth)
		lines = append(lines, style.Render(marker)+statusStyle.Render(sign)+" "+style.Render(name)+" "+cli)
	}
	if len(lines) == 0 {
		lines = append(lines, dim.Render(consoletext.Line(state.emptyLibrary(), innerWidth)))
	}
	return box(fill(lines, innerHeight), width, height)
}

func (state model) right(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	current, ok := state.current()
	if !ok {
		return box(dim.Render(consoletext.Line(state.emptyLibrary(), innerWidth)), width, height)
	}
	if !state.hasTab(state.tab) {
		state.tab = tabOverview
	}
	separator := dim.Render(strings.Repeat("─", innerWidth))
	content := state.tabStrip(innerWidth) + "\n" + separator + "\n" + state.tabBody(current, innerWidth, max(1, innerHeight-2))
	return box(content, width, height)
}

// tabStrip keeps the open tab in sight when the line is too short for all.
func (state model) tabStrip(width int) string {
	tabs := state.moduleTabs()
	labels, active := make([]string, len(tabs)), 0
	for index, tab := range tabs {
		labels[index] = state.tabLabel(tab)
		if tab == state.tab {
			active = index
		}
	}
	first, last := active, active
	length := func() int {
		total := 0
		for index := first; index <= last; index++ {
			total += ansi.StringWidth(labels[index]) + 2
		}
		if first > 0 {
			total += 2
		}
		if last < len(labels)-1 {
			total += 2
		}
		return total - 2
	}
	for grown := true; grown; {
		grown = false
		if last < len(labels)-1 {
			if last++; length() <= width {
				grown = true
			} else {
				last--
			}
		}
		if first > 0 {
			if first--; length() <= width {
				grown = true
			} else {
				first++
			}
		}
	}
	parts := []string{}
	if first > 0 {
		parts = append(parts, dim.Render("‹"))
	}
	for index := first; index <= last; index++ {
		if index == active {
			parts = append(parts, activeTab.Render(labels[index]))
		} else {
			parts = append(parts, dim.Render(labels[index]))
		}
	}
	if last < len(labels)-1 {
		parts = append(parts, dim.Render("›"))
	}
	return fitStyledLine(strings.Join(parts, "  "), width)
}

func moduleInteractive(module server.ModuleInfo) bool {
	return module.Console != nil && module.Console.Interactive()
}

func (state model) logs(module server.ModuleInfo, width, height int) string {
	entries, held := state.logHeld, !state.follow && state.logOf == module.Name
	if !held && state.engine != nil {
		entries = state.engine.GetLogs(module.Name)
	}
	if len(entries) == 0 {
		return fill([]string{dim.Render(consoletext.Line(state.t("No log output yet."), width))}, height)
	}
	if !held {
		return renderLogs(entries, width, height, 0, running.Render("↓"))
	}
	foot := state.t("The log stands still, F follows it")
	if state.logBack > 0 {
		foot += " · " + state.t("lines below: %d", state.logBack)
	}
	return renderLogs(entries, width, height, state.logBack, dim.Render(consoletext.Line(foot, width)))
}

// logRoom is how many lines of a log the open pane shows.
func (state model) logRoom() int {
	body := max(1, state.height-2)
	if state.width < 58 || body < 10 {
		return max(1, body-3)
	}
	return max(1, body-5)
}

// renderLogs shows the lines that end back lines before the last one.
func renderLogs(entries []string, width, height, back int, foot string) string {
	if height <= 0 {
		return ""
	}
	contentHeight := height
	if height > 1 {
		contentHeight--
	}
	end := max(min(len(entries), contentHeight), len(entries)-back)
	lines := make([]string, 0, height)
	for _, entry := range entries[max(0, end-contentHeight):end] {
		lines = append(lines, consoletext.Line(entry, width))
	}
	for len(lines) < contentHeight {
		lines = append(lines, "")
	}
	if height > 1 {
		lines = append(lines, foot)
	}
	return fill(lines, height)
}

func (state model) details(module server.ModuleInfo, width, height int) string {
	lines := append(wrappedRow(state.t("Command"), module.Command, width), wrappedRow(state.t("Folder"), module.WorkDir, width)...)
	lines = append(lines, row(state.t("Window"), state.yesNo(module.Frontend), width))
	if module.PID > 0 {
		lines = append(lines, row(state.t("Process"), fmt.Sprint(module.PID), width))
	}
	if len(module.Args) > 0 {
		lines = append(lines, wrappedRow(state.t("Arguments"), strings.Join(module.Args, " "), width)...)
	}
	if len(module.Parameters) > 0 {
		keys := make([]string, 0, len(module.Parameters))
		for key := range module.Parameters {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		lines = append(lines, "", dim.Render(state.t("Parameters:")))
		for _, key := range keys {
			lines = append(lines, consoletext.Line("  "+key+"="+fmt.Sprint(module.Parameters[key]), width))
		}
	}
	return fill(lines, height)
}

func (state model) moduleManagementView(module server.ModuleInfo, width, height int) (ModuleManagement, bool, string) {
	if _, ok := state.managementWorkspace(); !ok {
		return ModuleManagement{}, false, fill([]string{dim.Render(consoletext.Line(state.t("This host does not manage the Library."), width))}, height)
	}
	if state.moduleManagementLoading == module.Name {
		return ModuleManagement{}, false, fill([]string{warning.Render(consoletext.Line(state.spin()+" "+state.t("Loading"), width))}, height)
	}
	snapshot, ok := state.moduleManagement[module.Name]
	if !ok {
		return ModuleManagement{}, false, fill([]string{dim.Render(consoletext.Line(state.t("Press R to load."), width))}, height)
	}
	return snapshot, true, ""
}

func (state model) moduleConfigView(module server.ModuleInfo, width, height int) string {
	snapshot, ok, placeholder := state.moduleManagementView(module, width, height)
	if !ok {
		return placeholder
	}
	config := snapshot.Config
	lines := append(wrappedRow(state.t("Command"), config.Command, width), wrappedRow(state.t("Folder"), config.WorkDir, width)...)
	lines = append(lines, row(state.t("Version"), config.Version, width), row(state.t("Window"), state.yesNo(config.Frontend), width),
		row(state.t("Autostart"), state.onOff(config.Autostart), width))
	if len(config.Args) > 0 {
		lines = append(lines, wrappedRow(state.t("Arguments"), strings.Join(config.Args, " "), width)...)
	}
	keys := make([]string, 0, len(config.Env))
	secretNames := make(map[string]bool, len(config.SecretEnvKeys))
	for _, key := range config.SecretEnvKeys {
		secretNames[key] = true
	}
	for key := range config.Env {
		if secretNames[key] {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		lines = append(lines, "", dim.Render(state.t("Environment:")))
		for _, key := range keys {
			lines = append(lines, consoletext.Line("  "+key+"="+config.Env[key], width))
		}
	}
	if len(config.SecretEnvKeys) > 0 {
		secretKeys := append([]string(nil), config.SecretEnvKeys...)
		sort.Strings(secretKeys)
		lines = append(lines, "", dim.Render(state.t("Secrets, names only:")))
		for _, key := range secretKeys {
			lines = append(lines, consoletext.Line("  "+key+"="+state.t("[saved, write-only]"), width))
		}
	}
	return withHint(lines, state.t("Enter edit as JSON without secrets · R reload"), width, height)
}

// withHint keeps the last line for the keys of a pane, also when it is full.
func withHint(lines []string, hint string, width, height int) string {
	if height < 3 {
		return fill(lines, height)
	}
	if len(lines) > height-2 {
		lines = lines[:height-2]
	}
	for len(lines) < height-1 {
		lines = append(lines, "")
	}
	return fill(append(lines, help.Render(consoletext.Line(hint, width))), height)
}

// window returns the part of rows that shows the selected one.
func window(rows []string, selected, room int) []string {
	if room = max(1, room); len(rows) <= room {
		return rows
	}
	start := clamp(selected-room/2, 0, len(rows)-room)
	return rows[start : start+room]
}

func (state model) moduleGroupView(module server.ModuleInfo, width, height int) string {
	snapshot, ok, placeholder := state.moduleManagementView(module, width, height)
	if !ok {
		return placeholder
	}
	lines := []string{row(state.t("Group"), emptyAs(snapshot.GroupID, state.t("automatic")), width), ""}
	rows := []string{}
	for index, group := range snapshot.Groups {
		marker, style := "  ", dim
		if index == state.groupSelected {
			marker, style = "> ", selected
		}
		kind := state.t("own")
		if group.System {
			kind = state.t("built-in")
		}
		title := padCells(consoletext.Line(emptyAs(group.Title, group.ID), 22), 22)
		rows = append(rows, style.Render(consoletext.Line(fmt.Sprintf("%s%s %s %s", marker, title, padCells(kind, 10), state.t("modules: %d", group.ModuleCount)), width)))
	}
	if len(snapshot.Groups) == 0 {
		rows = append(rows, dim.Render(state.t("There are no groups.")))
	}
	lines = append(lines, window(rows, state.groupSelected, height-4)...)
	return withHint(lines, state.t("↑↓ select · Enter move here · R reload"), width, height)
}

func (state model) moduleVersionsView(module server.ModuleInfo, width, height int) string {
	snapshot, ok, placeholder := state.moduleManagementView(module, width, height)
	if !ok {
		return placeholder
	}
	lines := []string{row(state.t("Installed"), snapshot.Config.Version, width), ""}
	rows := []string{}
	for index, version := range snapshot.Versions {
		marker, style := "  ", dim
		if index == state.versionSelected {
			marker, style = "> ", selected
		}
		status := version.Channel
		if version.Active {
			status = state.t("active")
		} else if version.Latest {
			status = state.t("latest")
		}
		rows = append(rows, style.Render(consoletext.Line(fmt.Sprintf("%s%s %s %s", marker, padCells(version.Version, 18), padCells(emptyAs(status, "—"), 11), formatBytes(version.Size)), width)))
	}
	if len(snapshot.Versions) == 0 {
		rows = append(rows, dim.Render(state.t("There are no saved versions.")))
	}
	lines = append(lines, window(rows, state.versionSelected, height-4)...)
	return withHint(lines, state.t("Enter use this version · E export · D delete old ones"), width, height)
}

func (state model) modulePermissionsView(module server.ModuleInfo, width, height int) string {
	snapshot, ok, placeholder := state.moduleManagementView(module, width, height)
	if !ok {
		return placeholder
	}
	lines := []string{row(state.t("Policy"), state.policyLabel(snapshot.PolicyMode), width), ""}
	rows, chosen := []string{}, 0
	for index, consent := range snapshot.Consents {
		marker, style := "  ", dim
		if index == state.consentSelected {
			marker, style, chosen = "> ", selected, len(rows)
		}
		status := state.t("waiting")
		if consent.Decided && consent.Allowed {
			status = state.t("allowed")
		} else if consent.Decided {
			status = state.t("denied")
		}
		line := fmt.Sprintf("%s%s → %s.%s  [%s · %s]", marker, consent.Caller, consent.App, consent.Tool, status, state.t(effectLabel(consent.Effects)))
		rows = append(rows, style.Render(consoletext.Line(line, width)))
		if index != state.consentSelected {
			continue
		}
		note := func(text string) { rows = append(rows, dim.Render(consoletext.Line("    "+text, width))) }
		if consent.Why != "" {
			note(consent.Why)
		}
		if consent.ProviderID != "" {
			note(state.t("Provider: %s", fmt.Sprintf("%s (%s) · %s", emptyAs(consent.ProviderName, consent.ProviderID), consent.ProviderID, consent.ProviderType)))
			note(state.t("Address: %s", consent.Destination))
			note(state.t("Model: %s", emptyAs(consent.Model, state.t("not set"))))
			note(state.t("Limit: %s", consent.Limits))
			note(state.t("Left: %s", consent.Budget))
		}
	}
	if len(snapshot.Consents) == 0 {
		rows = append(rows, dim.Render(consoletext.Line(state.t("No permission needs a decision."), width)))
	}
	lines = append(lines, window(rows, chosen, height-4)...)
	return withHint(lines, state.t("↑↓ select · Y allow · D deny · R reload"), width, height)
}

func (state model) policyLabel(mode string) string {
	switch mode {
	case "declared":
		return state.t("only what a module declared")
	case "grants":
		return state.t("only what you allowed")
	case "disabled":
		return state.t("off")
	}
	return state.t("everything inside the declared API")
}

func (state model) providersView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	if state.workspaceLoading || !state.workspaceLoaded {
		return box(centerBlock([]string{state.spin() + " " + state.t("Loading providers")}, innerWidth, innerHeight), width, height)
	}
	paneNames := []string{state.t("Providers & models"), state.t("Publisher")}
	paneParts := make([]string, len(paneNames))
	for index, name := range paneNames {
		if index == state.providerPane {
			paneParts[index] = activeTab.Render(name)
		} else {
			paneParts[index] = dim.Render(name)
		}
	}
	lines := []string{fitStyledLine(strings.Join(paneParts, "  "), innerWidth), dim.Render(strings.Repeat("─", innerWidth))}
	contentHeight := max(1, innerHeight-len(lines))
	if state.providerPane == providerList {
		lines = append(lines, state.providersLines(innerWidth, contentHeight)...)
	} else {
		identity := []string{
			row(state.t("Publisher"), emptyAs(state.workspace.Identity.AuthorName, state.t("not set")), innerWidth),
			row("Quardexus ID", emptyAs(state.workspace.Identity.Account, state.t("not linked")), innerWidth), "",
			dim.Render(consoletext.Line(state.t("This name stands in the packages signed on this computer."), innerWidth)),
			dim.Render(consoletext.Line(state.t("The signing key never leaves the program."), innerWidth)), "",
		}
		if strings.TrimSpace(state.workspace.Identity.Account) != "" {
			identity = append(identity, warning.Render(consoletext.Line(state.t("Locked to Quardexus ID (%s).", state.workspace.Identity.Account), innerWidth)))
		} else {
			identity = append(identity, cyan.Render(consoletext.Line(state.t("Enter changes the name."), innerWidth)))
		}
		lines = append(lines, strings.Split(fill(identity, contentHeight), "\n")...)
	}
	return box(fill(lines, innerHeight), width, height)
}

func (state model) providersLines(width, height int) []string {
	rows := []string{}
	for index, provider := range state.workspace.Providers {
		marker, style := "  ", dim
		if index == state.providerSelected {
			marker, style = "> ", selected
		}
		status := state.t("ready")
		if !provider.Available {
			status = emptyAs(provider.Note, state.t("unavailable"))
		}
		if provider.Type == "builtin" && provider.Progress > 0 && provider.Progress < 1 {
			status = fmt.Sprintf("%s %d%%", emptyAs(provider.Note, state.t("loading")), int(provider.Progress*100))
		}
		rows = append(rows, style.Render(consoletext.Line(marker+columns(
			column{provider.Name, 24}, column{state.t(providerSurfaceLabel(provider)), 20},
			column{emptyAs(provider.Model, state.t("any model")), 24}, column{status, 0}), width)))
	}
	if len(state.workspace.Providers) == 0 && !state.showOfflineProviders {
		rows = append(rows, dim.Render("  "+state.t("No provider is set up or found.")))
	}
	if state.showOfflineProviders && len(state.workspace.AllLocalCLIProviders) > 0 {
		rows = append(rows, "", dim.Render(state.t("Everything Multidex looks for on this computer")))
		for _, provider := range state.workspace.AllLocalCLIProviders {
			status := state.t("not found")
			if provider.Available {
				status = state.t("ready")
			}
			rows = append(rows, dim.Render(consoletext.Line("  "+columns(
				column{provider.Name, 24}, column{state.t(providerSurfaceLabel(provider)), 20}, column{status, 0}), width)))
		}
	}
	return strings.Split(fill(window(rows, state.providerSelected, height), height), "\n")
}

type column struct {
	text  string
	width int // 0 leaves the rest of the line
}

func columns(cells ...column) string {
	parts := make([]string, len(cells))
	for index, cell := range cells {
		parts[index] = cell.text
		if cell.width > 0 {
			parts[index] = padCells(consoletext.Line(cell.text, cell.width), cell.width)
		}
	}
	return strings.Join(parts, " ")
}

func providerSurfaceLabel(provider Provider) string {
	switch strings.ToLower(strings.TrimSpace(provider.Surface)) {
	case "cli":
		return "CLI · Terminal"
	case "builtin":
		return "Local · Built-in"
	case "local":
		return "Local · API"
	case "api":
		return "API · Managed"
	}
	if provider.Managed {
		return "API · Managed"
	}
	if provider.Type == "cli" {
		return "CLI · Terminal"
	}
	return emptyAs(provider.Type, "Provider")
}

func (state model) settingsView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	if state.workspaceLoading || !state.workspaceLoaded {
		return box(centerBlock([]string{state.spin() + " " + state.t("Loading settings")}, innerWidth, innerHeight), width, height)
	}
	host := state.workspace.Host
	settings := settingsRows(host, state.language)
	rows, chosen, note := []string{}, 0, ""
	add := func(index int, label, current, detail string) {
		marker, style := "  ", dim
		if index == state.settingsSelected {
			marker, style, chosen, note = "> ", selected, len(rows), detail
		}
		rows = append(rows, style.Render(consoletext.Line(marker+columns(column{label, 30}, column{current, 0}), innerWidth)))
	}
	for index, item := range settings {
		add(index, item.label, item.current, item.detail)
	}
	if _, ok := state.mcpWorkspace(); ok {
		rows = append(rows, "", dim.Render(state.t("Access for other programs (MCP) and debugging")))
		for index, item := range mcpSettingsRows(state.mcpSettings, state.language) {
			add(len(settings)+index, item.label, item.current, item.detail)
		}
	}
	lines := []string{row(state.t("API port"), fmt.Sprint(host.Port), innerWidth), ""}
	foot := firstLines(note, innerWidth, 2)
	boundary := running.Render(consoletext.Line(state.t("The host answers only this computer or asks for a token."), innerWidth))
	if host.ExposureWarning {
		boundary = warning.Render(consoletext.Line(state.t("⚠ The network can control this host: no MULTIDEX_ADMIN_TOKEN is set."), innerWidth))
	}
	lines = append(lines, window(rows, chosen, innerHeight-len(lines)-len(foot)-2)...)
	for len(lines) < innerHeight-len(foot)-1 {
		lines = append(lines, "")
	}
	lines = append(append(lines, styledLines(dim, foot)...), boundary)
	return box(fill(lines, innerHeight), width, height)
}

func (state model) sharingView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	if state.workspaceLoading || !state.workspaceLoaded {
		return box(centerBlock([]string{state.spin() + " " + state.t("Loading")}, innerWidth, innerHeight), width, height)
	}
	localTab, remoteTab := dim.Render(state.t("My modules")), dim.Render(state.t("Store"))
	if state.sharingPane == 0 {
		localTab = activeTab.Render(state.t("My modules"))
	} else {
		remoteTab = activeTab.Render(state.t("Store"))
	}
	lines := []string{fitStyledLine(localTab+"  "+remoteTab, innerWidth), dim.Render(strings.Repeat("─", innerWidth))}
	if state.sharingPane == 1 {
		lines = append(lines, state.remoteSharingLines(innerWidth, max(1, innerHeight-2))...)
		return box(fill(lines, innerHeight), width, height)
	}
	sharing := state.workspace.Sharing
	lines = append(lines, row(state.t("My address"), sharing.LocalStoreURL, innerWidth), row(state.t("Archive"), sharing.ArchivePath, innerWidth), "")
	rows, chosen := []string{}, 0
	add := func(index int, text string) {
		marker, style := "  ", dim
		if index == state.sharingSelected {
			marker, style, chosen = "> ", selected, len(rows)
		}
		rows = append(rows, style.Render(consoletext.Line(marker+text, innerWidth)))
	}
	add(0, columns(column{state.t("Share modules with others"), 26}, column{state.onOff(sharing.Enabled), 0}))
	add(1, columns(column{state.t("Store address"), 26}, column{emptyAs(sharing.DefaultStoreURL, state.t("not set")), 0}))
	rows = append(rows, "", dim.Render(state.t("Which modules others can see")))
	for index, app := range sharing.Apps {
		status := state.t("no saved package")
		if app.Archived && app.Shared {
			status = state.t("shared")
		} else if app.Archived {
			status = state.t("only here")
		}
		add(index+2, columns(column{app.DisplayName, 26}, column{app.Version, 12}, column{status, 0}))
	}
	if len(sharing.Apps) == 0 {
		rows = append(rows, dim.Render("  "+state.t("No module is installed.")))
	}
	lines = append(lines, window(rows, chosen, innerHeight-len(lines))...)
	return box(fill(lines, innerHeight), width, height)
}

func (state model) remoteSharingLines(width, height int) []string {
	lines := []string{row(state.t("Store"), state.workspace.Sharing.DefaultStoreURL, width), ""}
	if state.remoteLoading {
		lines = append(lines, warning.Render(state.spin()+" "+state.t("Fetching and checking the signed catalog")))
	} else if len(state.remotePackages) == 0 {
		lines = append(lines, dim.Render(state.t("Press L to load the catalog.")))
	}
	rows := []string{}
	for index, pkg := range state.remotePackages {
		marker, style := "  ", dim
		if index == state.remoteSelected {
			marker, style = "> ", selected
		}
		status := state.t("can be installed")
		if state.installing != "" && state.installing == emptyAs(pkg.DisplayName, pkg.Name) {
			status = state.spin() + " " + state.t("being installed")
		} else if pkg.Installed {
			status = state.t("installed")
		}
		rows = append(rows, style.Render(consoletext.Line(marker+columns(column{emptyAs(pkg.DisplayName, pkg.Name), 26}, column{pkg.Version, 12}, column{status, 0}), width)))
	}
	lines = append(lines, window(rows, state.remoteSelected, height-len(lines)-2)...)
	for len(lines) < height-1 {
		lines = append(lines, "")
	}
	lines = append(lines, dim.Render(consoletext.Line(state.t("Every package is checked against its digest and signature."), width)))
	return strings.Split(fill(lines, height), "\n")
}

func (state model) loadingView() string {
	width, height := state.width, state.height
	logo := buildLogo(strings.ToUpper(state.options.Title))
	if width < 52 || height < len(logo)+9 {
		logo = []string{strings.ToUpper(state.options.Title)}
	}
	status := state.spin() + "  " + state.t(emptyAs(state.loadStatus, "Starting"))
	if state.phase == phaseFailed {
		status = "×  " + state.loadError.Error()
	}
	pulseWidth := clamp(width-20, 8, 40)
	pulse := make([]rune, pulseWidth)
	for index := range pulse {
		pulse[index] = '·'
	}
	if pulseWidth > 0 {
		pulse[state.frame%pulseWidth] = '◆'
	}
	phaseLabel := state.t("BOOT SEQUENCE")
	if state.phase == phaseInterface {
		phaseLabel = state.t("ENTERING WORKSPACE")
	}
	lines := []string{magenta.Render("Q U A R D E X U S"), ""}
	lines = append(lines, logo...)
	lines = append(lines, "", cyan.Render(phaseLabel), dim.Render(string(pulse)), status)
	return centerBlock(lines, width, height)
}

func (state model) inputView() string {
	title := ""
	var input inputState
	if state.input != nil {
		input = *state.input
		title = input.title
	}
	if state.providerForm != nil {
		title = state.t("Provider, step %d of %d", state.providerForm.step+1, len(providerFields)) + " · " + title
	}
	innerWidth := max(1, state.width-8)
	contentHeight := max(1, state.height-8)
	contents := renderInputContents(input, innerWidth, contentHeight)
	helpText := state.t("Enter save · Esc cancel · Ctrl+U clear")
	if input.multiline {
		helpText = state.t("Ctrl+S save · Enter new line · Esc cancel")
	}
	lines := []string{cyan.Render(consoletext.Line(title, innerWidth)), ""}
	lines = append(lines, contents...)
	if input.errorText != "" {
		lines = append(lines, "", failed.Render(consoletext.Line(input.errorText, innerWidth)))
	}
	lines = append(lines, "", help.Render(consoletext.Line(helpText, innerWidth)))
	return centerBlock(lines, state.width, state.height)
}

func renderInputContents(input inputState, width, height int) []string {
	cursor := input.cursor
	if !input.cursorReady {
		cursor = len(input.value)
	}
	cursor = clamp(cursor, 0, len(input.value))
	display := append([]rune(nil), input.value...)
	if input.secret {
		for index, char := range display {
			if char != '\n' {
				display[index] = '•'
			}
		}
	}
	display = append(display, 0)
	copy(display[cursor+1:], display[cursor:])
	display[cursor] = '█'

	physical := make([]string, 0)
	cursorLine := 0
	for _, logical := range strings.Split(string(display), "\n") {
		wrapped := consoletext.Wrap(logical, max(1, width))
		if len(wrapped) == 0 {
			wrapped = []string{""}
		}
		for _, line := range wrapped {
			if strings.ContainsRune(line, '█') {
				cursorLine = len(physical)
			}
			physical = append(physical, consoletext.Line(line, width))
		}
	}
	if len(physical) <= height {
		return physical
	}
	start := clamp(cursorLine-height/2, 0, len(physical)-height)
	return physical[start : start+height]
}

// short keeps a name that somebody else wrote in its place inside a question.
func short(name string) string { return consoletext.Line(name, 60) }

func (state model) confirmWidth() int { return max(1, min(state.width-4, 76)) }

func (state model) confirmTitle() []string {
	return firstLines(state.confirm.title, state.confirmWidth(), max(1, state.height/2))
}

// confirmDetail is the text under a question, and how many lines of it fit.
func (state model) confirmDetail() (lines []string, room int) {
	for _, text := range state.confirm.detail {
		lines = append(lines, consoletext.Words(text, state.confirmWidth())...)
	}
	return lines, max(1, state.height-len(state.confirmTitle())-4)
}

func (state model) confirmView() string {
	confirm := state.confirm
	helpText := state.t("Enter/Y yes · N/Esc no")
	switch {
	case confirm.action == "remote-trust-install":
		helpText = state.t("Y trust and install · O install once · N/Esc no")
	case confirm.action == "approval":
		helpText = state.t("Y allow · N refuse · Esc later")
	case confirm.letter:
		helpText = state.t("Y yes · N/Esc no")
	}
	lines := styledLines(warning, state.confirmTitle())
	if detail, room := state.confirmDetail(); len(detail) > 0 {
		start := clamp(confirm.scroll, 0, max(0, len(detail)-room))
		end := min(len(detail), start+room)
		lines = append(append(lines, ""), detail[start:end]...)
		if below := len(detail) - end; below > 0 {
			helpText = state.t("↑↓ lines below: %d", below) + " · " + helpText
		}
	}
	return centerBlock(append(lines, "", fitStyledLine(helpText, state.width)), state.width, state.height)
}

func (state model) choiceView() string {
	width := state.confirmWidth()
	lines := append(styledLines(warning, firstLines(state.t("How should %s run?", short(state.choice.title)), width, 2)), "")
	for index, option := range state.choice.options {
		way := state.t("on this computer (%s)", option.Target)
		if option.Container {
			way = state.t("in a container (%s)", option.Target)
		}
		lines = append(lines, consoletext.Line(fmt.Sprintf("%d  %s", index+1, way), width))
	}
	return centerBlock(append(lines, "", state.t("A number chooses · Esc cancels the installation")), state.width, state.height)
}

func (state model) spin() string { return spinnerFrames[state.frame%len(spinnerFrames)] }
