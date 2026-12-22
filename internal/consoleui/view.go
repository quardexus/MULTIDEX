// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"fmt"
	"sort"
	"strings"
	"time"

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
		return "Starting…"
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
	header := state.header()
	footer := state.footer()
	bodyHeight := max(1, state.height-2)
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
	brand := fmt.Sprintf(" ◆ %s%s  ·  %d/%d ACTIVE", strings.ToUpper(state.options.Title), version, runningCount, len(state.modules))
	navigation := "[1 " + state.tr("nav.library", "Library") + "]"
	if state.options.Workspace != nil {
		if state.hasAgentWorkspace() {
			navigation += "  [2 " + state.tr("nav.agent", "Agent") + "]  [3 " + state.tr("nav.providers", "Providers") + "]  [4 " + state.tr("nav.sharing", "Sharing") + "]  [5 " + state.tr("nav.settings", "Settings") + "]"
		} else {
			navigation += "  [2 " + state.tr("nav.providers", "Providers") + "]  [3 " + state.tr("nav.sharing", "Sharing") + "]  [4 " + state.tr("nav.settings", "Settings") + "]"
		}
	}
	available := state.width - ansi.StringWidth(brand) - ansi.StringWidth(navigation)
	line := brand
	if available >= 2 {
		line += strings.Repeat(" ", available) + navigation
	}
	return cyan.Render(consoletext.Line(line, state.width))
}

func (state model) footer() string {
	text := " q quit"
	switch state.screen {
	case screenModules:
		text = " ↑↓ select · s start/stop · a autostart · ←→ pane · o config · g group · v versions · p API"
		if state.tab == tabVersions {
			text += " · e export · d delete old"
		}
		if current, ok := state.current(); ok && moduleInteractive(current) && state.tab < tabConfig {
			text += " · enter CLI"
		}
		text += " · q quit"
	case screenAgent:
		text = " Enter send · Ctrl+L convs · Ctrl+N new · Ctrl+P/O/E/G route · Ctrl+T think · Ctrl+Y mem · Ctrl+X stop · Ctrl+C quit"
	case screenProviders:
		if state.providerPane == providerList {
			text = " tab section · ↑↓ select · enter edit/load/unload · n add · x remove · r refresh · q quit"
		} else {
			text = " tab section · enter/e edit publisher identity · q quit"
		}
	case screenSharing:
		if state.sharingPane == 0 {
			text = " tab remote store · ↑↓ select · enter/space change · r refresh · q quit"
		} else {
			text = " tab local sharing · l load · ↑↓ select · enter install · u store URL · q quit"
		}
	case screenSettings:
		text = " ↑↓ select · enter/space change · r refresh · q quit"
	}
	if state.lastError != "" {
		return failed.Render(consoletext.Line(" ERROR · "+state.lastError, state.width))
	}
	if state.notice != "" {
		return running.Render(consoletext.Line(" "+state.notice, state.width))
	}
	return help.Render(consoletext.Line(text, state.width))
}

func (state model) modulesView(width, height int) string {
	if width < 58 || height < 10 {
		return state.compactModules(width, height)
	}
	leftWidth := clamp(width*32/100, 24, 34)
	if width-leftWidth < 30 {
		leftWidth = width - 30
	}
	left := state.left(leftWidth, height)
	right := state.right(width-leftWidth, height)
	return lipgloss.JoinHorizontal(lipgloss.Top, left, right)
}

func (state model) compactModules(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	lines := []string{}
	if current, ok := state.current(); ok {
		if state.tab != tabOverview && innerHeight >= 2 {
			var body string
			switch state.tab {
			case tabLogs:
				body = state.logs(current, innerWidth, innerHeight)
			case tabDetails:
				body = state.details(current, innerWidth, innerHeight)
			case tabConfig:
				body = state.moduleConfigView(current, innerWidth, innerHeight)
			case tabGroup:
				body = state.moduleGroupView(current, innerWidth, innerHeight)
			case tabVersions:
				body = state.moduleVersionsView(current, innerWidth, innerHeight)
			case tabPermissions:
				body = state.modulePermissionsView(current, innerWidth, innerHeight)
			}
			return box(body, width, height)
		}
		status := strings.ToUpper(current.Status)
		if current.Name == state.busyModule {
			status = state.spin() + " " + strings.ToUpper(state.busyAction)
		}
		lines = append(lines, selected.Render(consoletext.Line(current.Name+"  "+status, innerWidth)))
		lines = append(lines, dim.Render(fmt.Sprintf("Library entry %d of %d", state.selected+1, len(state.visibleModules()))))
		if innerHeight > 3 {
			lines = append(lines, "", consoletext.Line(current.LastError, innerWidth))
		}
	} else {
		lines = append(lines, dim.Render("No Library entries configured."))
	}
	return box(strings.Join(lines, "\n"), width, height)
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
		marker, style := "  ", dim
		if index == state.selected {
			marker, style = "> ", selected
		}
		status, statusStyle := "STP", dim
		switch module.Status {
		case "running":
			status, statusStyle = "RUN", running
		case "starting", "stopping":
			status, statusStyle = "...", warning
		case "error":
			status, statusStyle = "ERR", failed
		}
		if module.Name == state.busyModule {
			status, statusStyle = state.spin()+"  ", warning
		}
		cli := "   "
		if moduleInteractive(module) {
			cli = cyan.Render("CLI")
		}
		nameWidth := max(1, innerWidth-10)
		name := padCells(consoletext.Line(module.Name, nameWidth), nameWidth)
		lines = append(lines, style.Render(marker+name)+" "+cli+" "+statusStyle.Render(status))
	}
	if len(lines) == 0 {
		if state.moduleFilter != "" {
			lines = append(lines, dim.Render("No modules match /"+state.moduleFilter))
		} else {
			lines = append(lines, dim.Render("Library is empty"))
		}
	}
	return box(fill(lines, innerHeight), width, height)
}

func (state model) right(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	current, ok := state.current()
	if !ok {
		return box(dim.Render("No Library entries configured."), width, height)
	}
	tabCount := state.moduleTabCount()
	if state.tab >= tabCount {
		state.tab = 0
	}
	tabParts := make([]string, tabCount)
	for index, fallback := range tabs[:tabCount] {
		name := state.tabLabel(index, fallback)
		if index == state.tab {
			tabParts[index] = activeTab.Render(name)
		} else {
			tabParts[index] = dim.Render(name)
		}
	}
	bodyHeight := max(1, innerHeight-2)
	var body string
	switch state.tab {
	case tabOverview:
		body = state.overview(current, innerWidth, bodyHeight)
	case tabLogs:
		body = state.logs(current, innerWidth, bodyHeight)
	case tabDetails:
		body = state.details(current, innerWidth, bodyHeight)
	case tabConfig:
		body = state.moduleConfigView(current, innerWidth, bodyHeight)
	case tabGroup:
		body = state.moduleGroupView(current, innerWidth, bodyHeight)
	case tabVersions:
		body = state.moduleVersionsView(current, innerWidth, bodyHeight)
	case tabPermissions:
		body = state.modulePermissionsView(current, innerWidth, bodyHeight)
	}
	separator := dim.Render(strings.Repeat("─", innerWidth))
	content := fitStyledLine(strings.Join(tabParts, "  "), innerWidth) + "\n" + separator + "\n" + body
	return box(content, width, height)
}

func moduleInteractive(module server.ModuleInfo) bool {
	return module.Console != nil && module.Console.Interactive()
}

func (state model) overview(module server.ModuleInfo, width, height int) string {
	lines := []string{row("Name", module.Name, width), row("Status", module.Status, width), row("Autostart", onOff(module.Autostart), width)}
	if module.Name == state.busyModule {
		lines = append(lines, row("Action", state.spin()+" "+state.busyAction, width))
	}
	if module.Port > 0 {
		lines = append(lines, row("Port", fmt.Sprint(module.Port), width))
	}
	if module.PID > 0 {
		lines = append(lines, row("PID", fmt.Sprint(module.PID), width))
	}
	if module.StartTime != nil {
		lines = append(lines, row("Uptime", formatDuration(time.Since(*module.StartTime)), width))
	}
	if module.LastError != "" {
		lines = append(lines, "", failed.Render(consoletext.Line(module.LastError, width)))
	}
	if !moduleInteractive(module) {
		lines = append(lines, "", dim.Render(consoletext.Line("Native CLI: not provided; lifecycle, logs, details, and management remain available.", width)))
	}
	return fill(lines, height)
}

func (state model) logs(module server.ModuleInfo, width, height int) string {
	entries := []string{}
	if state.engine != nil {
		entries = state.engine.GetLogs(module.Name)
	}
	return renderLogs(entries, width, height, state.follow, state.logOffset)
}

func renderLogs(entries []string, width, height int, follow bool, offset int) string {
	if height <= 0 {
		return ""
	}
	contentHeight := height
	showFollow := follow && height > 1
	if showFollow {
		contentHeight--
	}
	start := 0
	if len(entries) > contentHeight {
		start = len(entries) - contentHeight
		if !follow {
			start = max(0, start-offset)
		}
	}
	lines := make([]string, 0, height)
	for index := start; index < len(entries) && len(lines) < contentHeight; index++ {
		lines = append(lines, consoletext.Line(entries[index], width))
	}
	if len(lines) == 0 {
		lines = append(lines, dim.Render("No log output yet."))
	}
	for len(lines) < contentHeight {
		lines = append(lines, "")
	}
	if showFollow {
		lines = append(lines, running.Render("↓ follow"))
	}
	return fill(lines, height)
}

func (state model) details(module server.ModuleInfo, width, height int) string {
	lines := []string{row("Command", module.Command, width), row("Workdir", module.WorkDir, width), row("Frontend", onOff(module.Frontend), width)}
	if len(module.Args) > 0 {
		lines = append(lines, row("Arguments", strings.Join(module.Args, " "), width))
	}
	if len(module.Parameters) > 0 {
		keys := make([]string, 0, len(module.Parameters))
		for key := range module.Parameters {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		lines = append(lines, "", dim.Render("Parameters:"))
		for _, key := range keys {
			lines = append(lines, consoletext.Line("  "+key+"="+fmt.Sprint(module.Parameters[key]), width))
		}
	}
	return fill(lines, height)
}

func (state model) moduleManagementView(module server.ModuleInfo, width, height int) (ModuleManagement, bool, string) {
	if _, ok := state.managementWorkspace(); !ok {
		return ModuleManagement{}, false, fill([]string{dim.Render(consoletext.Line("This host does not provide Multidex Library management.", width))}, height)
	}
	if state.moduleManagementLoading == module.Name {
		return ModuleManagement{}, false, fill([]string{warning.Render(state.spin() + " Loading " + module.Name + " management data…")}, height)
	}
	snapshot, ok := state.moduleManagement[module.Name]
	if !ok {
		return ModuleManagement{}, false, fill([]string{dim.Render("Press R to load management data.")}, height)
	}
	return snapshot, true, ""
}

func (state model) moduleConfigView(module server.ModuleInfo, width, height int) string {
	snapshot, ok, placeholder := state.moduleManagementView(module, width, height)
	if !ok {
		return placeholder
	}
	config := snapshot.Config
	lines := []string{
		row("Command", config.Command, width), row("Workdir", config.WorkDir, width),
		row("Version", config.Version, width), row("Frontend", onOff(config.Frontend), width),
		row("Autostart", onOff(config.Autostart), width),
	}
	if len(config.Args) > 0 {
		lines = append(lines, row("Arguments", strings.Join(config.Args, " "), width))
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
		lines = append(lines, "", dim.Render("Environment:"))
		for _, key := range keys {
			lines = append(lines, consoletext.Line("  "+key+"="+config.Env[key], width))
		}
	}
	if len(config.SecretEnvKeys) > 0 {
		secretKeys := append([]string(nil), config.SecretEnvKeys...)
		sort.Strings(secretKeys)
		lines = append(lines, "", dim.Render("Secrets (names only):"))
		for _, key := range secretKeys {
			lines = append(lines, consoletext.Line("  "+key+"=[saved, write-only]", width))
		}
	}
	lines = append(lines, "", cyan.Render("Enter/E: edit secret-free JSON · R: reload"))
	return fill(lines, height)
}

func (state model) moduleGroupView(module server.ModuleInfo, width, height int) string {
	snapshot, ok, placeholder := state.moduleManagementView(module, width, height)
	if !ok {
		return placeholder
	}
	lines := []string{row("Current group", emptyAs(snapshot.GroupID, "automatic"), width), ""}
	for index, group := range snapshot.Groups {
		marker, style := "  ", dim
		if index == state.groupSelected {
			marker, style = "> ", selected
		}
		kind := "custom"
		if group.System {
			kind = "system"
		}
		line := fmt.Sprintf("%s%-22s %-10s %d entries", marker, emptyAs(group.Title, group.ID), kind, group.ModuleCount)
		lines = append(lines, style.Render(consoletext.Line(line, width)))
	}
	if len(snapshot.Groups) == 0 {
		lines = append(lines, dim.Render("No presentation groups are available."))
	}
	lines = append(lines, "", cyan.Render("↑↓ select · Enter assign · R reload"))
	return fill(lines, height)
}

func (state model) moduleVersionsView(module server.ModuleInfo, width, height int) string {
	snapshot, ok, placeholder := state.moduleManagementView(module, width, height)
	if !ok {
		return placeholder
	}
	lines := []string{row("Installed", snapshot.Config.Version, width), ""}
	for index, version := range snapshot.Versions {
		marker, style := "  ", dim
		if index == state.versionSelected {
			marker, style = "> ", selected
		}
		status := version.Channel
		if version.Active {
			status = "active"
		} else if version.Latest {
			status = "latest"
		}
		line := fmt.Sprintf("%s%-18s %-11s %s", marker, version.Version, emptyAs(status, "archived"), formatBytes(version.Size))
		lines = append(lines, style.Render(consoletext.Line(line, width)))
	}
	if len(snapshot.Versions) == 0 {
		lines = append(lines, dim.Render("No archived versions are available."))
	}
	lines = append(lines, "", cyan.Render("↑↓ select · Enter activate · R reload"))
	return fill(lines, height)
}

func (state model) modulePermissionsView(module server.ModuleInfo, width, height int) string {
	snapshot, ok, placeholder := state.moduleManagementView(module, width, height)
	if !ok {
		return placeholder
	}
	lines := []string{row("Policy", emptyAs(snapshot.PolicyMode, "open"), width), ""}
	for index, consent := range snapshot.Consents {
		marker, style := "  ", dim
		if index == state.consentSelected {
			marker, style = "> ", selected
		}
		status := "pending"
		if consent.Decided && consent.Allowed {
			status = "allowed"
		} else if consent.Decided {
			status = "denied"
		}
		line := fmt.Sprintf("%s%s → %s.%s  [%s/%s]", marker, consent.Caller, consent.App, consent.Tool, status, consent.Effects)
		lines = append(lines, style.Render(consoletext.Line(line, width)))
		if index == state.consentSelected && consent.Why != "" {
			lines = append(lines, dim.Render(consoletext.Line("    "+consent.Why, width)))
		}
		if index == state.consentSelected && consent.ProviderID != "" {
			lines = append(lines,
				dim.Render(consoletext.Line(fmt.Sprintf("    Provider: %s (%s) · %s", emptyAs(consent.ProviderName, consent.ProviderID), consent.ProviderID, consent.ProviderType), width)),
				dim.Render(consoletext.Line("    Destination: "+consent.Destination, width)),
				dim.Render(consoletext.Line("    Model: "+emptyAs(consent.Model, "not configured"), width)),
				dim.Render(consoletext.Line("    Hard quota: "+consent.Limits, width)),
				dim.Render(consoletext.Line("    Remaining / reset: "+consent.Budget, width)),
			)
		}
	}
	if len(snapshot.Consents) == 0 {
		lines = append(lines, dim.Render("No module API or provider permissions require a decision."))
	}
	lines = append(lines, "", cyan.Render("↑↓ select · Y allow · D deny · Enter toggle · R reload"))
	return fill(lines, height)
}

func (state model) providersView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	if state.workspaceLoading || !state.workspaceLoaded {
		return box(centerBlock([]string{state.spin() + " Loading providers"}, innerWidth, innerHeight), width, height)
	}
	paneNames := []string{"Providers & models", "Publisher identity"}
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
			magenta.Render("PACKAGE SIGNING IDENTITY"), "",
			row("Publisher", emptyAs(state.workspace.Identity.AuthorName, "not set"), innerWidth),
			row("Quardexus ID", emptyAs(state.workspace.Identity.Account, "local publisher"), innerWidth), "",
			dim.Render(consoletext.Line("This name is written into packages signed on this host.", innerWidth)),
			dim.Render(consoletext.Line("Private signing material never leaves the compiled backend.", innerWidth)), "",
		}
		if strings.TrimSpace(state.workspace.Identity.Account) != "" {
			identity = append(identity, warning.Render(consoletext.Line("Locked to Quardexus ID ("+state.workspace.Identity.Account+").", innerWidth)))
		} else {
			identity = append(identity, cyan.Render("Press Enter to edit the publisher name."))
		}
		lines = append(lines, strings.Split(fill(identity, contentHeight), "\n")...)
	}
	return box(fill(lines, innerHeight), width, height)
}

func (state model) providersLines(width, height int) []string {
	lines := []string{magenta.Render("PROVIDERS"), dim.Render("API providers, local engines, and detected CLIs")}
	for index, provider := range state.workspace.Providers {
		marker, style := "  ", dim
		if index == state.providerSelected {
			marker, style = "> ", selected
		}
		kind := providerSurfaceLabel(provider)
		status := "ready"
		if !provider.Available {
			status = emptyAs(provider.Note, "unavailable")
		}
		if provider.Type == "builtin" && provider.Progress > 0 && provider.Progress < 1 {
			status = fmt.Sprintf("%s %d%%", emptyAs(provider.Note, "loading"), int(provider.Progress*100))
		}
		modelName := emptyAs(provider.Model, "auto")
		line := fmt.Sprintf("%s%-20s %-18s %-12s %s", marker, provider.Name, kind, modelName, status)
		lines = append(lines, style.Render(consoletext.Line(line, width)))
	}
	if len(state.workspace.Providers) == 0 && !state.showOfflineProviders {
		lines = append(lines, dim.Render("  No providers configured or detected."))
	}
	if state.showOfflineProviders && len(state.workspace.AllLocalCLIProviders) > 0 {
		lines = append(lines, "", dim.Render("ALL LOCAL & CLI PROVIDERS (press v to collapse)"))
		for _, p := range state.workspace.AllLocalCLIProviders {
			st := "offline"
			if p.Available {
				st = "online"
			}
			line := fmt.Sprintf("  %-20s %-18s %s", p.Name, providerSurfaceLabel(p), st)
			lines = append(lines, dim.Render(consoletext.Line(line, width)))
		}
	}
	return strings.Split(fill(lines, height), "\n")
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
		return box(centerBlock([]string{state.spin() + " Loading platform settings"}, innerWidth, innerHeight), width, height)
	}
	host := state.workspace.Host
	rows := settingsRows(host, state.language)
	lines := []string{magenta.Render(state.tr("settings.title", "PLATFORM CONTROL")), row("API port", fmt.Sprint(host.Port), innerWidth), ""}
	for index, item := range rows {
		marker, style := "  ", dim
		if index == state.settingsSelected {
			marker, style = "> ", selected
		}
		line := fmt.Sprintf("%s%-22s %s", marker, item.label, item.current)
		lines = append(lines, style.Render(consoletext.Line(line, innerWidth)))
		if index == state.settingsSelected && innerHeight >= 12 {
			lines = append(lines, dim.Render(consoletext.Line("    "+item.detail, innerWidth)))
		}
	}
	if _, ok := state.mcpWorkspace(); ok {
		mrows := mcpSettingsRows(state.mcpSettings)
		lines = append(lines, "", magenta.Render("MCP & DEBUG"))
		for mi, item := range mrows {
			selIdx := len(rows) + mi
			marker, style := "  ", dim
			if selIdx == state.settingsSelected {
				marker, style = "> ", selected
			}
			line := fmt.Sprintf("%s%-22s %s", marker, item.label, item.current)
			lines = append(lines, style.Render(consoletext.Line(line, innerWidth)))
		}
	}
	if host.ExposureWarning {
		lines = append(lines, "", warning.Render(consoletext.Line("⚠ LAN access is enabled without MULTIDEX_ADMIN_TOKEN", innerWidth)),
			dim.Render(consoletext.Line("Set the token or enable Only localhost to require a protected boundary.", innerWidth)))
	} else {
		lines = append(lines, "", running.Render("◆ Network boundary protected"))
	}
	return box(fill(lines, innerHeight), width, height)
}

func (state model) sharingView(width, height int) string {
	innerWidth, innerHeight := max(1, width-4), max(1, height-2)
	if state.workspaceLoading || !state.workspaceLoaded {
		return box(centerBlock([]string{state.spin() + " Loading sharing workspace"}, innerWidth, innerHeight), width, height)
	}
	localTab, remoteTab := dim.Render("Local sharing"), dim.Render("Remote store")
	if state.sharingPane == 0 {
		localTab = activeTab.Render("Local sharing")
	} else {
		remoteTab = activeTab.Render("Remote store")
	}
	tabs := fitStyledLine(localTab+"  "+remoteTab, innerWidth)
	if state.sharingPane == 1 {
		lines := []string{tabs, dim.Render(strings.Repeat("─", innerWidth))}
		lines = append(lines, state.remoteSharingLines(innerWidth, max(1, innerHeight-2))...)
		return box(fill(lines, innerHeight), width, height)
	}
	sharing := state.workspace.Sharing
	controls := []struct{ label, current string }{
		{"Allow app sharing", onOff(sharing.Enabled)},
		{"Remote store", emptyAs(sharing.DefaultStoreURL, "not set")},
	}
	lines := []string{tabs, dim.Render(strings.Repeat("─", innerWidth)), magenta.Render("DEX DISTRIBUTION FABRIC"), row("Local catalog", sharing.LocalStoreURL, innerWidth), row("Archive", sharing.ArchivePath, innerWidth)}
	lines = append(lines, "")
	for index, item := range controls {
		marker, style := "  ", dim
		if index == state.sharingSelected {
			marker, style = "> ", selected
		}
		lines = append(lines, style.Render(consoletext.Line(fmt.Sprintf("%s%-19s %s", marker, item.label, item.current), innerWidth)))
	}
	lines = append(lines, "", dim.Render("SHARED PACKAGES"))
	for index, app := range sharing.Apps {
		selection := index + 2
		marker, style := "  ", dim
		if selection == state.sharingSelected {
			marker, style = "> ", selected
		}
		status := "not archived"
		if app.Archived && app.Shared {
			status = "shared"
		} else if app.Archived {
			status = "private"
		}
		lines = append(lines, style.Render(consoletext.Line(fmt.Sprintf("%s%-24s %-12s %s", marker, app.DisplayName, app.Version, status), innerWidth)))
	}
	if len(sharing.Apps) == 0 {
		lines = append(lines, dim.Render("  No installed packages are available."))
	}
	return box(fill(lines, innerHeight), width, height)
}

func (state model) remoteSharingLines(width, height int) []string {
	lines := []string{magenta.Render("VERIFIED REMOTE CATALOG"), row("Store", state.workspace.Sharing.DefaultStoreURL, width), ""}
	if state.remoteLoading {
		lines = append(lines, warning.Render(state.spin()+" Fetching and verifying signed catalog…"))
	} else if len(state.remotePackages) == 0 {
		lines = append(lines, dim.Render("Press L to load the remote catalog."))
	}
	for index, pkg := range state.remotePackages {
		marker, style := "  ", dim
		if index == state.remoteSelected {
			marker, style = "> ", selected
		}
		status := "available"
		if pkg.Installed {
			status = "installed/update"
		}
		line := fmt.Sprintf("%s%-25s %-13s %s", marker, emptyAs(pkg.DisplayName, pkg.Name), pkg.Version, status)
		lines = append(lines, style.Render(consoletext.Line(line, width)))
	}
	lines = append(lines, "", dim.Render(consoletext.Line("Packages are digest-checked and source-signed by the compiled backend.", width)))
	return strings.Split(fill(lines, height), "\n")
}

func (state model) loadingView() string {
	width, height := state.width, state.height
	logo := buildLogo(strings.ToUpper(state.options.Title))
	if width < 52 || height < len(logo)+9 {
		logo = []string{strings.ToUpper(state.options.Title)}
	}
	status := state.spin() + "  " + emptyAs(state.loadStatus, "Starting")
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
	phaseLabel := "BOOT SEQUENCE"
	if state.phase == phaseInterface {
		phaseLabel = "ENTERING WORKSPACE"
	}
	lines := []string{magenta.Render("Q U A R D E X U S"), ""}
	lines = append(lines, logo...)
	lines = append(lines, "", cyan.Render(phaseLabel), dim.Render(string(pulse)), status)
	return centerBlock(lines, width, height)
}

func (state model) inputView() string {
	title := "Input"
	var input inputState
	if state.input != nil {
		input = *state.input
		title = input.title
	}
	if state.providerForm != nil {
		title = fmt.Sprintf("Provider setup %d/%d · %s", state.providerForm.step+1, len(providerFields), title)
	}
	innerWidth := max(1, state.width-8)
	contentHeight := max(1, state.height-8)
	contents := renderInputContents(input, innerWidth, contentHeight)
	helpText := "Enter save · Esc cancel · arrows move · Ctrl+U clear"
	if input.multiline {
		helpText = "Ctrl+S validate/save · Enter newline · arrows move · Esc cancel"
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

func (state model) confirmView() string {
	helpText := "Enter/y confirm · n/Esc cancel"
	if state.confirm.action == "remote-trust-install" {
		helpText = "Enter/y trust source and install · o install once · n/Esc cancel"
	}
	lines := []string{warning.Render(consoletext.Line(state.confirm.title, max(1, state.width-4))), "", helpText}
	return centerBlock(lines, state.width, state.height)
}

func (state model) spin() string { return spinnerFrames[state.frame%len(spinnerFrames)] }
