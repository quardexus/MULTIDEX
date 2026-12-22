// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

func (state model) handleKey(key tea.KeyMsg) (tea.Model, tea.Cmd) { //nolint:gocyclo
	if state.phase != phaseReady {
		if key.String() == "q" || key.String() == "ctrl+c" {
			return state.quit()
		}
		return state, nil
	}
	if state.providerForm != nil {
		return state.handleProviderFormKey(key)
	}
	if state.input != nil {
		return state.handleInputKey(key)
	}
	if state.confirm != nil {
		return state.handleConfirmKey(key)
	}
	switch key.String() {
	case "q", "ctrl+c":
		if state.screen == screenAgent && key.String() == "q" {
			break
		}
		return state.quit()
	case "1":
		if state.screen == screenAgent && !state.agent.convListOpen {
			break
		}
		state.screen = screenModules
		return state, nil
	case "2":
		if state.screen == screenAgent && !state.agent.convListOpen {
			break
		}
		if state.options.Workspace != nil {
			if state.hasAgentWorkspace() {
				state.screen = screenAgent
				return state, state.refreshAgentScreen()
			}
			state.screen = screenProviders
			return state, state.refreshWorkspace()
		}
	case "3":
		if state.screen == screenAgent && !state.agent.convListOpen {
			break
		}
		if state.options.Workspace != nil {
			if state.hasAgentWorkspace() {
				state.screen = screenProviders
			} else {
				state.screen = screenSharing
			}
			return state, state.refreshWorkspace()
		}
	case "4":
		if state.screen == screenAgent && !state.agent.convListOpen {
			break
		}
		if state.options.Workspace != nil {
			if state.hasAgentWorkspace() {
				state.screen = screenSharing
			} else {
				state.screen = screenSettings
			}
			return state, state.refreshWorkspace()
		}
	case "5":
		if state.screen == screenAgent && !state.agent.convListOpen {
			break
		}
		if state.options.Workspace != nil && state.hasAgentWorkspace() {
			state.screen = screenSettings
			return state, tea.Batch(state.refreshWorkspace(), state.refreshMCPSettings())
		}
	}
	switch state.screen {
	case screenModules:
		return state.handleModuleKey(key)
	case screenAgent:
		return state.handleAgentKey(key)
	case screenProviders:
		return state.handleProvidersKey(key)
	case screenSharing:
		return state.handleSharingKey(key)
	case screenSettings:
		return state.handleSettingsKey(key)
	}
	return state, nil
}

func (state model) handleModuleKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "up", "k":
		if state.adjustManagementSelection(-1) {
			return state, nil
		}
		if state.selected > 0 {
			state.selected--
			state.logOffset = 0
		}
	case "down", "j":
		if state.adjustManagementSelection(1) {
			return state, nil
		}
		if state.selected+1 < len(state.visibleModules()) {
			state.selected++
			state.logOffset = 0
		}
	case "tab", "right", "l":
		if _, ok := state.current(); ok {
			state.tab = (state.tab + 1) % state.moduleTabCount()
			state.logOffset = 0
			return state, state.refreshCurrentManagementPane()
		}
	case "shift+tab", "left", "h":
		if _, ok := state.current(); ok {
			count := state.moduleTabCount()
			state.tab = (state.tab + count - 1) % count
			state.logOffset = 0
			return state, state.refreshCurrentManagementPane()
		}
	case "/":
		state.input = &inputState{kind: inputModuleSearch, title: "Filter modules (empty clears filter)", value: []rune(state.moduleFilter)}
		return state, nil
	case "esc":
		if state.moduleFilter != "" {
			state.moduleFilter = ""
			state.selected = 0
		}
		return state, nil
	case "c":
		if current, ok := state.current(); ok && state.busyModule == "" {
			if !moduleInteractive(current) {
				state.notice = "Module is GUI-only (no native console mode declared)"
				return state, nil
			}
			if current.Status != "running" {
				state.busyModule, state.busyAction = current.Name, "start"
				return state, state.startAndOpenModuleConsole(current.Name)
			}
			process, err := state.engine.ModuleConsole(current.Name)
			if err != nil {
				state.lastError = err.Error()
				break
			}
			return state, tea.Exec(process, func(err error) tea.Msg { return consoleExitMsg{err: err} })
		}
	case "enter":
		if state.tab >= tabConfig {
			return state.handleModuleManagementEnter()
		}
		if current, ok := state.current(); ok && state.busyModule == "" {
			if !moduleInteractive(current) {
				state.notice = "Module is GUI-only (no native console mode declared)"
				break
			}
			if current.Status != "running" {
				state.busyModule, state.busyAction = current.Name, "start"
				return state, state.startAndOpenModuleConsole(current.Name)
			}
			process, err := state.engine.ModuleConsole(current.Name)
			if err != nil {
				state.lastError = err.Error()
				break
			}
			return state, tea.Exec(process, func(err error) tea.Msg { return consoleExitMsg{err: err} })
		}
	case "s":
		if current, ok := state.current(); ok && state.busyModule == "" {
			action := "start"
			if current.Status == "running" || current.Status == "starting" {
				action = "stop"
			}
			state.busyModule, state.busyAction = current.Name, action
			engine := state.engine
			workspace, managed := state.managementWorkspace()
			return state, state.command(func(ctx context.Context) tea.Msg {
				var err error
				if managed {
					err = workspace.ControlModule(ctx, current.Name, action)
				} else if action == "stop" {
					err = engine.StopModule(current.Name)
				} else {
					err = engine.StartModule(current.Name)
				}
				return actionMsg{module: current.Name, action: action, err: err}
			})
		}
	case "a":
		if current, ok := state.current(); ok && state.busyModule == "" {
			state.busyModule, state.busyAction = current.Name, "autostart"
			engine := state.engine
			workspace, managed := state.managementWorkspace()
			return state, state.command(func(ctx context.Context) tea.Msg {
				var err error
				if managed {
					err = workspace.SetModuleAutostart(ctx, current.Name, !current.Autostart)
				} else {
					err = engine.SetModuleAutostart(current.Name, !current.Autostart)
				}
				return actionMsg{module: current.Name, action: "autostart", err: err}
			})
		}
	case "f":
		if _, ok := state.current(); ok && state.tab == tabLogs {
			state.follow = !state.follow
		}
	case "pgup":
		if _, ok := state.current(); ok && state.tab == tabLogs {
			state.follow = false
			state.logOffset += 5
		}
	case "pgdown":
		if _, ok := state.current(); ok && state.tab == tabLogs {
			state.logOffset = max(0, state.logOffset-5)
		}
	case "e":
		if state.tab == tabConfig {
			return state.openModuleConfigEditor()
		}
		if state.tab == tabVersions {
			return state.openVersionExport()
		}
	case "i":
		if state.options.Workspace != nil {
			state.input = &inputState{kind: inputInstall, title: "Path to a .qbox package"}
		}
	case "x", "delete":
		if current, ok := state.current(); ok && state.options.Workspace != nil {
			state.confirm = &confirmState{title: "Uninstall " + current.Name + "?", action: "uninstall", name: current.Name}
		}
	case "o":
		if _, ok := state.managementWorkspace(); !ok {
			break
		}
		state.tab = tabConfig
		return state, state.refreshCurrentManagementPane()
	case "g":
		if _, ok := state.managementWorkspace(); !ok {
			break
		}
		state.tab = tabGroup
		return state, state.refreshCurrentManagementPane()
	case "v":
		if _, ok := state.managementWorkspace(); !ok {
			break
		}
		state.tab = tabVersions
		return state, state.refreshCurrentManagementPane()
	case "p":
		if _, ok := state.managementWorkspace(); !ok {
			break
		}
		state.tab = tabPermissions
		return state, state.refreshCurrentManagementPane()
	case "r":
		return state, state.refreshCurrentManagementPane()
	case "y":
		if state.tab == tabPermissions {
			return state.decideCurrentConsent(true)
		}
	case "d":
		if state.tab == tabPermissions {
			return state.decideCurrentConsent(false)
		}
		if state.tab == tabVersions {
			current, ok := state.current()
			cw, okCW := state.versionPruneWorkspace()
			if !ok || !okCW {
				break
			}
			return state, state.command(func(ctx context.Context) tea.Msg {
				preview, err := cw.PreviewModuleVersionPrune(ctx, current.Name)
				return modulePrunePreviewMsg{module: current.Name, preview: preview, err: err}
			})
		}
	}
	return state, nil
}

func (state model) openVersionExport() (tea.Model, tea.Cmd) {
	current, ok := state.current()
	exporter, supported := state.options.Workspace.(VersionExportWorkspace)
	if !ok || !supported {
		state.lastError = "Version export is unavailable in this host"
		return state, nil
	}
	snapshot, loaded := state.moduleManagement[current.Name]
	if !loaded || len(snapshot.Versions) == 0 {
		return state, state.refreshModuleManagement(current.Name)
	}
	_ = exporter // capability was intentionally checked before opening input
	version := snapshot.Versions[clamp(state.versionSelected, 0, len(snapshot.Versions)-1)]
	if _, aware := state.options.Workspace.(ChannelVersionExportWorkspace); !aware && archiveChannelAmbiguous(snapshot.Versions, version.Version) {
		state.lastError = "This host cannot select an archive channel for this version"
		return state, nil
	}
	filename := version.Filename
	if strings.TrimSpace(filename) == "" {
		filename = fmt.Sprintf("%s-%s.qbox", current.Name, version.Version)
	}
	if strings.EqualFold(filepath.Ext(filename), ".qdex") {
		filename = strings.TrimSuffix(filename, filepath.Ext(filename)) + ".qbox"
	}
	value := []rune(filepath.Clean(filename))
	state.input = &inputState{
		kind: inputVersionExport, title: "Export archived version (existing files are never overwritten)",
		value: value, cursor: len(value), cursorReady: true, name: current.Name, aux: version.Version, channel: version.Channel,
	}
	return state, nil
}

func archiveChannelAmbiguous(versions []ModuleVersion, version string) bool {
	count := 0
	for _, candidate := range versions {
		if candidate.Version == version {
			count++
		}
	}
	return count > 1
}

func (state model) moduleTabCount() int {
	if _, ok := state.managementWorkspace(); ok {
		return len(tabs)
	}
	return tabConfig
}

func (state *model) refreshCurrentManagementPane() tea.Cmd {
	if state.tab < tabConfig {
		return nil
	}
	current, ok := state.current()
	if !ok {
		return nil
	}
	return state.refreshModuleManagement(current.Name)
}

func (state *model) adjustManagementSelection(delta int) bool {
	if state.tab < tabGroup {
		return false
	}
	current, ok := state.current()
	if !ok {
		return true
	}
	snapshot, loaded := state.moduleManagement[current.Name]
	if !loaded {
		return true
	}
	switch state.tab {
	case tabGroup:
		state.groupSelected = clamp(state.groupSelected+delta, 0, max(0, len(snapshot.Groups)-1))
	case tabVersions:
		state.versionSelected = clamp(state.versionSelected+delta, 0, max(0, len(snapshot.Versions)-1))
	case tabPermissions:
		state.consentSelected = clamp(state.consentSelected+delta, 0, max(0, len(snapshot.Consents)-1))
	default:
		return false
	}
	return true
}

func (state model) handleModuleManagementEnter() (tea.Model, tea.Cmd) {
	current, ok := state.current()
	if !ok {
		return state, nil
	}
	workspace, managed := state.managementWorkspace()
	if !managed {
		state.lastError = "Module management is unavailable in this host"
		return state, nil
	}
	snapshot, loaded := state.moduleManagement[current.Name]
	if !loaded {
		return state, state.refreshModuleManagement(current.Name)
	}
	switch state.tab {
	case tabConfig:
		return state.openModuleConfigEditor()
	case tabGroup:
		if len(snapshot.Groups) == 0 {
			return state, nil
		}
		group := snapshot.Groups[clamp(state.groupSelected, 0, len(snapshot.Groups)-1)]
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SetModuleGroup(ctx, current.Name, group.ID)
			return moduleManagementActionMsg{module: current.Name, action: "group", err: err}
		})
	case tabVersions:
		if len(snapshot.Versions) == 0 {
			return state, nil
		}
		version := snapshot.Versions[clamp(state.versionSelected, 0, len(snapshot.Versions)-1)]
		if version.Active {
			state.notice = current.Name + " " + version.Version + " is already active"
			return state, nil
		}
		if _, aware := state.options.Workspace.(ChannelVersionActivationWorkspace); !aware && archiveChannelAmbiguous(snapshot.Versions, version.Version) {
			state.lastError = "This host cannot select an archive channel for this version"
			return state, nil
		}
		label := current.Name + " " + version.Version
		if version.Channel != "" {
			label += " (" + version.Channel + ")"
		}
		state.confirm = &confirmState{
			title:  "Activate " + label + "?",
			action: "activate-version", name: current.Name, value: version.Version, channel: version.Channel,
		}
	case tabPermissions:
		if len(snapshot.Consents) == 0 {
			return state, nil
		}
		return state.decideCurrentConsent(!snapshot.Consents[clamp(state.consentSelected, 0, len(snapshot.Consents)-1)].Allowed)
	}
	return state, nil
}

func (state model) openModuleConfigEditor() (tea.Model, tea.Cmd) {
	current, ok := state.current()
	if !ok {
		return state, nil
	}
	if _, managed := state.managementWorkspace(); !managed {
		state.lastError = "Module configuration is unavailable in this host"
		return state, nil
	}
	snapshot, loaded := state.moduleManagement[current.Name]
	if !loaded {
		return state, state.refreshModuleManagement(current.Name)
	}
	config := snapshot.Config
	config.Env = make(map[string]string, len(snapshot.Config.Env))
	secretKeys := make(map[string]bool, len(config.SecretEnvKeys))
	for _, key := range config.SecretEnvKeys {
		secretKeys[key] = true
	}
	for key, value := range snapshot.Config.Env {
		if !secretKeys[key] {
			config.Env[key] = value
		}
	}
	raw, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		state.lastError = err.Error()
		return state, nil
	}
	state.input = &inputState{
		kind: inputModuleConfig, title: "Module config JSON (secret values stay write-only)", value: []rune(string(raw)),
		multiline: true, cursor: len([]rune(string(raw))), cursorReady: true, name: current.Name,
	}
	return state, nil
}

func (state model) decideCurrentConsent(allow bool) (tea.Model, tea.Cmd) {
	current, ok := state.current()
	if !ok {
		return state, nil
	}
	workspace, managed := state.managementWorkspace()
	snapshot, loaded := state.moduleManagement[current.Name]
	if !managed || !loaded || len(snapshot.Consents) == 0 {
		return state, nil
	}
	consent := snapshot.Consents[clamp(state.consentSelected, 0, len(snapshot.Consents)-1)]
	action := "consent-deny"
	if allow {
		action = "consent-allow"
	}
	return state, state.command(func(ctx context.Context) tea.Msg {
		err := workspace.DecideModuleConsent(ctx, consent, allow)
		return moduleManagementActionMsg{module: current.Name, action: action, err: err}
	})
}

func (state model) handleProvidersKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	if !state.workspaceLoaded {
		return state, state.refreshWorkspace()
	}
	switch key.String() {
	case "tab", "right", "shift+tab", "left":
		state.providerPane = (state.providerPane + 1) % 2
		return state, nil
	}
	if state.providerPane == providerList {
		return state.handleProviderKey(key)
	}
	if key.String() == "a" || key.String() == "enter" || key.String() == "e" {
		if strings.TrimSpace(state.workspace.Identity.Account) != "" {
			state.notice = "Publisher name is locked to Quardexus ID (" + state.workspace.Identity.Account + ")"
			return state, nil
		}
		state.input = &inputState{kind: inputAuthor, title: "Publisher name", value: []rune(state.workspace.Identity.AuthorName)}
	}
	return state, nil
}

func (state model) handleProviderKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "up", "k":
		if state.providerSelected > 0 {
			state.providerSelected--
		}
	case "down", "j":
		if state.providerSelected+1 < len(state.workspace.Providers) {
			state.providerSelected++
		}
	case "n":
		state.startProviderForm(Provider{Type: "openai", Managed: true, Available: true})
	case "e", "enter":
		if state.providerSelected < len(state.workspace.Providers) {
			provider := state.workspace.Providers[state.providerSelected]
			if provider.Managed {
				state.startProviderForm(provider)
			} else if provider.Type == "builtin" {
				action := "activate"
				messageAction := "provider-activate"
				if provider.Available || provider.Active {
					action, messageAction = "unload", "provider-unload"
				}
				workspace := state.options.Workspace
				return state, state.command(func(ctx context.Context) tea.Msg {
					err := workspace.ControlProvider(ctx, provider.ID, action)
					return workspaceActionMsg{action: messageAction, err: err}
				})
			}
		}
	case "delete", "x":
		if state.providerSelected < len(state.workspace.Providers) {
			provider := state.workspace.Providers[state.providerSelected]
			if provider.Managed {
				state.confirm = &confirmState{title: "Remove provider " + provider.Name + "?", action: "delete-provider", name: provider.ID}
			}
		}
	case "v":
		state.showOfflineProviders = !state.showOfflineProviders
		return state, nil
	case "r":
		return state, state.refreshWorkspace()
	}
	return state, nil
}

func (state model) handleSettingsKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	if !state.workspaceLoaded {
		return state, state.refreshWorkspace()
	}
	switch key.String() {
	case "up", "k":
		state.settingsSelected = max(0, state.settingsSelected-1)
	case "down", "j":
		total := len(settingsRows(state.workspace.Host, state.language))
		if _, ok := state.mcpWorkspace(); ok {
			total += len(mcpSettingsRows(state.mcpSettings))
		}
		state.settingsSelected = min(max(0, total-1), state.settingsSelected+1)
	case "enter", " ":
		settings := state.workspace.Host
		rows := settingsRows(settings, state.language)
		if state.settingsSelected >= len(rows) {
			if mw, ok := state.mcpWorkspace(); ok {
				mrows := mcpSettingsRows(state.mcpSettings)
				idx := state.settingsSelected - len(rows)
				if idx >= 0 && idx < len(mrows) {
					mrow := mrows[idx]
					if mrow.inputKind != 0 {
						state.input = &inputState{kind: mrow.inputKind, title: mrow.label, value: []rune(mrow.current)}
						return state, nil
					}
					patch := mrow.toggle(state.mcpSettings)
					return state, state.command(func(ctx context.Context) tea.Msg {
						if err := mw.SaveMCPSettings(ctx, patch); err != nil {
							return agentActionMsg{err: err}
						}
						snap, err := mw.MCPSettings(ctx)
						return mcpSettingsMsg{snapshot: snap, err: err}
					})
				}
			}
			return state, nil
		}
		if len(rows) == 0 {
			return state, nil
		}
		row := rows[clamp(state.settingsSelected, 0, len(rows)-1)]
		if row.apply == nil {
			if state.language == "ru" {
				state.language = "en"
			} else {
				state.language = "ru"
			}
			state.options.Language = state.language
			state.notice = state.tr("settings.language", "Terminal language") + ": " + state.language
			return state, nil
		}
		row.apply(&settings)
		state.workspaceLoading = true
		workspace := state.options.Workspace
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SaveHostSettings(ctx, settings)
			return workspaceActionMsg{action: "host-settings", err: err}
		})
	case "r":
		return state, state.refreshWorkspace()
	}
	return state, nil
}

type settingsRow struct {
	label   string
	detail  string
	current string
	apply   func(*HostSettings)
}

func settingsRows(host HostSettings, languages ...string) []settingsRow {
	language := "en"
	if len(languages) > 0 {
		language = normalizeTerminalLanguage(languages[0])
	}
	tr := func(key, fallback string) string { return terminalText(language, key, fallback) }
	rows := []settingsRow{
		{
			label: tr("settings.autostart", "Autostart Library"), detail: "Launch Library entries marked for autostart during engine init",
			current: onOff(host.AutostartModules), apply: func(settings *HostSettings) { settings.AutostartModules = !settings.AutostartModules },
		},
		{
			label: tr("settings.localhost", "Only localhost"), detail: "Restrict the management API to this machine",
			current: onOff(host.OnlyLocalhost), apply: func(settings *HostSettings) { settings.OnlyLocalhost = !settings.OnlyLocalhost },
		},
		{
			label: tr("settings.policy", "App API policy"), detail: "Open, declaration-based, or explicit per-tool grants",
			current: emptyAs(host.BusPolicyMode, "open"), apply: func(settings *HostSettings) {
				modes := []string{"open", "declared", "grants"}
				current := 0
				for index, mode := range modes {
					if mode == settings.BusPolicyMode {
						current = index
						break
					}
				}
				settings.BusPolicyMode = modes[(current+1)%len(modes)]
			},
		},
		{
			label: tr("settings.browser", "Open browser"), detail: "Open the web interface when a browser host starts",
			current: onOff(host.OpenBrowser), apply: func(settings *HostSettings) { settings.OpenBrowser = !settings.OpenBrowser },
		},
	}
	currentKey := "language.en"
	if language == "ru" {
		currentKey = "language.ru"
	}
	rows = append(rows, settingsRow{
		label: tr("settings.language", "Terminal language"), detail: tr("settings.language.detail", "Changes this terminal only"),
		current: tr(currentKey, language), apply: nil,
	})
	return rows
}

func (state model) handleSharingKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	if !state.workspaceLoaded {
		return state, state.refreshWorkspace()
	}
	if key.String() == "tab" || key.String() == "right" || key.String() == "left" || key.String() == "shift+tab" {
		state.sharingPane = (state.sharingPane + 1) % 2
		return state, nil
	}
	if state.sharingPane == 1 {
		switch key.String() {
		case "up", "k":
			state.remoteSelected = max(0, state.remoteSelected-1)
		case "down", "j":
			state.remoteSelected = min(max(0, len(state.remotePackages)-1), state.remoteSelected+1)
		case "u":
			state.input = &inputState{kind: inputStoreURL, title: "Default remote store URL", value: []rune(state.workspace.Sharing.DefaultStoreURL)}
		case "l", "r":
			return state, state.loadRemoteCatalog()
		case "enter", " ":
			if state.remoteSelected >= 0 && state.remoteSelected < len(state.remotePackages) && !state.remoteLoading {
				pkg := state.remotePackages[state.remoteSelected]
				workspace := state.options.Workspace
				return state, state.command(func(ctx context.Context) tea.Msg {
					err := workspace.InstallRemotePackage(ctx, pkg, RemoteSourceDecision{})
					return packageMsg{action: "remote-install", name: pkg.Name, err: err}
				})
			}
		}
		return state, nil
	}
	maxSelection := len(state.workspace.Sharing.Apps) + 1
	switch key.String() {
	case "up", "k":
		state.sharingSelected = max(0, state.sharingSelected-1)
	case "down", "j":
		state.sharingSelected = min(maxSelection, state.sharingSelected+1)
	case "d":
		sharing := state.workspace.Sharing
		sharing.DefaultStoreURL = ""
		state.workspaceLoading = true
		workspace := state.options.Workspace
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SaveSharingSettings(ctx, sharing)
			return workspaceActionMsg{action: "sharing-settings", err: err}
		})
	case "r":
		return state, state.refreshWorkspace()
	case "enter", " ":
		sharing := state.workspace.Sharing
		switch state.sharingSelected {
		case 0:
			sharing.Enabled = !sharing.Enabled
			state.workspaceLoading = true
			workspace := state.options.Workspace
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := workspace.SaveSharingSettings(ctx, sharing)
				return workspaceActionMsg{action: "sharing-settings", err: err}
			})
		case 1:
			state.input = &inputState{kind: inputStoreURL, title: "Default remote store URL", value: []rune(sharing.DefaultStoreURL)}
		default:
			index := state.sharingSelected - 2
			if index >= 0 && index < len(sharing.Apps) {
				app := sharing.Apps[index]
				if !app.Archived {
					state.lastError = "This app has no archived .qbox package"
					break
				}
				workspace := state.options.Workspace
				return state, state.command(func(ctx context.Context) tea.Msg {
					err := workspace.SetSharedApp(ctx, app.Name, !app.Shared)
					return workspaceActionMsg{action: "shared-app", err: err}
				})
			}
		}
	}
	return state, nil
}

func (state model) handleConfirmKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	confirm := state.confirm
	switch key.String() {
	case "n", "esc":
		state.confirm = nil
		return state, nil
	case "o":
		if confirm.action != "remote-trust-install" {
			return state, nil
		}
		state.confirm = nil
		workspace := state.options.Workspace
		decision := RemoteSourceDecision{Action: "install_once", Pubkey: confirm.source.Pubkey,
			Fingerprint: confirm.source.Fingerprint, CandidateSHA256: confirm.source.CandidateSHA256}
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.InstallRemotePackage(ctx, confirm.remote, decision)
			return packageMsg{action: "remote-install", name: confirm.remote.Name, err: err}
		})
	case "y", "enter":
		state.confirm = nil
		workspace := state.options.Workspace
		if confirm.action == "remote-trust-install" {
			decision := RemoteSourceDecision{Action: "trust_and_install", Pubkey: confirm.source.Pubkey,
				Fingerprint: confirm.source.Fingerprint, CandidateSHA256: confirm.source.CandidateSHA256}
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := workspace.InstallRemotePackage(ctx, confirm.remote, decision)
				return packageMsg{action: "remote-install", name: confirm.remote.Name, err: err}
			})
		}
		if confirm.action == "prune-versions" {
			cw, ok := state.versionPruneWorkspace()
			if !ok {
				return state, nil
			}
			return state, state.command(func(ctx context.Context) tea.Msg {
				deleted, err := cw.PruneModuleVersions(ctx, confirm.name, confirm.prune)
				if err != nil {
					return moduleManagementActionMsg{module: confirm.name, action: "prune", err: err}
				}
				return moduleManagementActionMsg{module: confirm.name, action: "prune", detail: fmt.Sprintf("deleted %d old version(s)", deleted)}
			})
		}
		if confirm.action == "uninstall" {
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := workspace.UninstallModule(ctx, confirm.name)
				return packageMsg{action: "uninstall", name: confirm.name, err: err}
			})
		}
		if confirm.action == "delete-provider" {
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := workspace.DeleteProvider(ctx, confirm.name)
				return packageMsg{action: "delete-provider", name: confirm.name, err: err}
			})
		}
		if confirm.action == "activate-version" {
			management, ok := workspace.(ModuleManagementWorkspace)
			if !ok {
				return state, state.command(func(context.Context) tea.Msg {
					return moduleManagementActionMsg{module: confirm.name, action: "version", err: fmt.Errorf("module version management is unavailable")}
				})
			}
			state.busyModule, state.busyAction = confirm.name, "version"
			return state, state.command(func(ctx context.Context) tea.Msg {
				var err error
				if aware, ok := workspace.(ChannelVersionActivationWorkspace); ok {
					err = aware.ActivateModuleVersionChannel(ctx, confirm.name, confirm.value, confirm.channel)
				} else {
					err = management.ActivateModuleVersion(ctx, confirm.name, confirm.value)
				}
				return moduleManagementActionMsg{module: confirm.name, action: "version", err: err}
			})
		}
		if confirm.action == "trust-install" {
			return state, state.command(func(ctx context.Context) tea.Msg {
				err := workspace.TrustAndInstallPackage(ctx, confirm.name, confirm.trust)
				return packageMsg{action: "install", name: confirm.name, err: err}
			})
		}
	}
	return state, nil
}
