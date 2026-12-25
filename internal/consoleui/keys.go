// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/quardexus/dexus/server"
)

func (state model) handleKey(key tea.KeyMsg) (tea.Model, tea.Cmd) { //nolint:gocyclo
	if key.Type == tea.KeyRunes && len(key.Runes) > 1 {
		key.Paste = true // a pasted "enter" or "delete" is a word, not a key
	}
	if state.phase != phaseReady {
		if pressed := commandKey(key).String(); pressed == "q" || pressed == "ctrl+c" {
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
	if (state.confirm != nil || state.choice != nil) && state.frame < state.quietUntil {
		state.quietUntil = state.frame + quietFrames
		return state, nil
	}
	if state.confirm != nil {
		return state.handleConfirmKey(commandKey(key))
	}
	if state.choice != nil {
		return state.handleChoiceKey(key)
	}
	if state.helpOpen {
		state.helpOpen = false
		return state, nil
	}
	// A message stands in the footer until the next key.
	state.lastError, state.notice = "", ""
	typing := state.screen == screenAgent && !state.agent.convListOpen
	if !typing {
		key = commandKey(key)
	}
	pressed := key.String()
	if pressed == "ctrl+c" || pressed == "q" && state.screen != screenAgent {
		return state.quit()
	}
	if pressed == "f1" || pressed == "?" && !typing {
		state.helpOpen = true
		return state, nil
	}
	if number, ok := strings.CutPrefix(pressed, "alt+"); ok || !typing {
		if index := strings.Index("123456789", number); len(number) == 1 && index >= 0 && index < len(state.screens()) {
			return state.openScreen(state.screens()[index].screen)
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

func (state model) openScreen(screen int) (tea.Model, tea.Cmd) {
	entered := state.screen != screen
	state.screen = screen
	switch screen {
	case screenModules:
		if entered {
			state.orderLibrary()
			state.summariesLoading = true
			return state, state.refreshSummaries()
		}
		return state, nil
	case screenAgent:
		return state, state.refreshAgentScreen()
	case screenSettings:
		return state, tea.Batch(state.refreshWorkspace(), state.refreshMCPSettings())
	}
	return state, state.refreshWorkspace()
}

// openTab opens a pane of the selected module and loads what it shows.
func (state model) openTab(tab int) (tea.Model, tea.Cmd) {
	state.followLog()
	state.tab, state.actions.form = tab, nil
	if tab == tabActions {
		if current, ok := state.current(); ok && (state.actions.module != current.Name || state.actions.failure != "") {
			return state, state.loadActions(current.Name)
		}
		return state, nil
	}
	return state, state.refreshCurrentManagementPane()
}

// nextTab is the pane beside the open one.
func (state model) nextTab(step int) int {
	tabs := state.moduleTabs()
	index := max(0, slices.Index(tabs, state.tab))
	return tabs[(index+step+len(tabs))%len(tabs)]
}

func (state model) openModuleConsole(current server.ModuleInfo) (tea.Model, tea.Cmd) {
	if !moduleInteractive(current) {
		state.notice = state.t("This module is GUI-only: it has no terminal interface of its own")
		return state, nil
	}
	if current.Status != "running" {
		state.begin(current.Name, moduleBusy{action: "start"})
		return state, state.startAndOpenModuleConsole(current.Name)
	}
	process, err := state.engine.ModuleConsole(current.Name)
	if err != nil {
		state.lastError = err.Error()
		return state, nil
	}
	return state, tea.Exec(terminalProgram{process}, func(err error) tea.Msg { return consoleExitMsg{err: err} })
}

// waitFor names what a module is busy with.
func (state model) waitFor(module string) (tea.Model, tea.Cmd) {
	state.notice = fmt.Sprintf("%s: %s", state.title(module), state.t(busyLabel(state.busy[module].action)))
	return state, nil
}

// followLog shows the end of the log again.
func (state *model) followLog() {
	state.follow, state.logOf, state.logHeld, state.logBack = true, "", nil, 0
}

// holdLog lets the log stand still: a new line does not move what is read.
func (state *model) holdLog(module string) {
	if state.logOf == module {
		return
	}
	state.follow, state.logOf, state.logHeld, state.logBack = false, module, []string{}, 0
	if state.engine != nil {
		state.logHeld = slices.Clone(state.engine.GetLogs(module))
	}
}

func (state model) handleModuleKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	if state.tab == tabActions {
		if next, command, handled := state.handleActionsKey(key); handled {
			return next, command
		}
	}
	switch key.String() {
	case "up", "k":
		if state.adjustManagementSelection(-1) {
			return state, nil
		}
		if state.selected > 0 {
			state.selected--
			state.followLog()
		}
	case "down", "j":
		if state.adjustManagementSelection(1) {
			return state, nil
		}
		if state.selected+1 < len(state.visibleModules()) {
			state.selected++
			state.followLog()
		}
	case "tab", "right", "l":
		if _, ok := state.current(); ok {
			return state.openTab(state.nextTab(1))
		}
	case "shift+tab", "left", "h":
		if _, ok := state.current(); ok {
			return state.openTab(state.nextTab(-1))
		}
	case "/":
		state.input = &inputState{kind: inputModuleSearch, title: state.t("Search the Library; an empty line shows everything"), value: []rune(state.moduleFilter)}
		return state, nil
	case "esc":
		if state.tab != tabOverview {
			return state.openTab(tabOverview)
		}
		if state.moduleFilter != "" {
			state.moduleFilter = ""
			state.selected = 0
		}
		return state, nil
	case "c":
		if current, ok := state.current(); ok {
			if _, waits := state.busy[current.Name]; waits {
				return state.waitFor(current.Name)
			}
			return state.openModuleConsole(current)
		}
	case "enter":
		if state.tab >= tabConfig {
			return state.handleModuleManagementEnter()
		}
		if current, ok := state.current(); ok {
			if _, runs := state.actionsWorkspace(); runs && !moduleInteractive(current) {
				return state.openTab(tabActions)
			}
			if _, waits := state.busy[current.Name]; waits {
				return state.waitFor(current.Name)
			}
			return state.openModuleConsole(current)
		}
	case "s":
		if current, ok := state.current(); ok {
			busy, waits := state.busy[current.Name]
			if waits && busy.action != "start" {
				return state.waitFor(current.Name)
			}
			action := "start"
			if waits || current.Status == "running" || current.Status == "starting" {
				action = "stop"
			}
			state.begin(current.Name, moduleBusy{action: action})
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
		if current, ok := state.current(); ok {
			if _, waits := state.busy[current.Name]; waits {
				return state.waitFor(current.Name)
			}
			state.begin(current.Name, moduleBusy{action: "autostart"})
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
		if current, ok := state.current(); ok && state.tab == tabLogs {
			if state.follow {
				state.holdLog(current.Name)
			} else {
				state.followLog()
			}
		}
	case "pgup":
		if current, ok := state.current(); ok && state.tab == tabLogs {
			state.holdLog(current.Name)
			state.logBack = min(state.logBack+5, max(0, len(state.logHeld)-state.logRoom()))
		}
	case "pgdown":
		state.logBack = max(0, state.logBack-5)
	case "e":
		if state.tab == tabConfig {
			return state.openModuleConfigEditor()
		}
		if state.tab == tabVersions {
			return state.openVersionExport()
		}
	case "i":
		if state.installing != "" {
			state.notice = state.t("Installing %s", state.installing)
			return state, nil
		}
		if state.options.Workspace != nil {
			state.input = &inputState{kind: inputInstall, title: state.t("Path to a .qbox file")}
		}
	case "x", "delete":
		if current, ok := state.current(); ok && state.options.Workspace != nil {
			state.confirm = &confirmState{title: state.t("Uninstall %s?", state.title(current.Name)), action: "uninstall", name: current.Name}
		}
	case "o":
		if _, ok := state.managementWorkspace(); ok {
			return state.openTab(tabConfig)
		}
	case "g":
		if _, ok := state.managementWorkspace(); ok {
			return state.openTab(tabGroup)
		}
	case "v":
		if _, ok := state.managementWorkspace(); ok {
			return state.openTab(tabVersions)
		}
	case "p":
		if _, ok := state.managementWorkspace(); ok {
			return state.openTab(tabPermissions)
		}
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
		state.lastError = state.t("This host cannot export versions")
		return state, nil
	}
	snapshot, loaded := state.moduleManagement[current.Name]
	if !loaded || len(snapshot.Versions) == 0 {
		return state, state.refreshModuleManagement(current.Name)
	}
	_ = exporter // capability was intentionally checked before opening input
	version := snapshot.Versions[clamp(state.versionSelected, 0, len(snapshot.Versions)-1)]
	if _, aware := state.options.Workspace.(ChannelVersionExportWorkspace); !aware && archiveChannelAmbiguous(snapshot.Versions, version.Version) {
		state.lastError = state.t("This host cannot choose between the channels of this version")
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
		kind: inputVersionExport, title: state.t("Save this version as; an existing file is never replaced"),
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

// moduleTabs lists the panes this host can fill, in the order they stand.
func (state model) moduleTabs() []int {
	tabs := []int{tabOverview}
	if _, ok := state.actionsWorkspace(); ok {
		tabs = append(tabs, tabActions)
	}
	tabs = append(tabs, tabLogs, tabDetails)
	if _, ok := state.managementWorkspace(); ok {
		tabs = append(tabs, tabConfig, tabGroup, tabVersions, tabPermissions)
	}
	return tabs
}

func (state model) hasTab(tab int) bool { return slices.Contains(state.moduleTabs(), tab) }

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
		state.lastError = state.t("This host does not manage the Library.")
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
			state.notice = state.t("%s %s is already in use", state.title(current.Name), version.Version)
			return state, nil
		}
		if _, aware := state.options.Workspace.(ChannelVersionActivationWorkspace); !aware && archiveChannelAmbiguous(snapshot.Versions, version.Version) {
			state.lastError = state.t("This host cannot choose between the channels of this version")
			return state, nil
		}
		label := state.title(current.Name) + " " + version.Version
		if version.Channel != "" {
			label += " (" + version.Channel + ")"
		}
		state.confirm = &confirmState{
			title:  state.t("Use %s?", label),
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
		state.lastError = state.t("This host does not manage the Library.")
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
		kind: inputModuleConfig, title: state.t("Configuration as JSON; secret values are not shown"), value: []rune(string(raw)),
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
			state.notice = state.t("Locked to Quardexus ID (%s).", state.workspace.Identity.Account)
			return state, nil
		}
		state.input = &inputState{kind: inputAuthor, title: state.t("Publisher name"), value: []rune(state.workspace.Identity.AuthorName)}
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
				state.confirm = &confirmState{title: state.t("Remove provider %s?", provider.Name), action: "delete-provider", name: provider.ID}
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
		state.settingsSelected = min(max(0, state.settingsCount()-1), state.settingsSelected+1)
	case "enter", " ":
		settings := state.workspace.Host
		rows := settingsRows(settings, state.language)
		if state.settingsSelected >= len(rows) {
			if mw, ok := state.mcpWorkspace(); ok {
				mrows := mcpSettingsRows(state.mcpSettings, state.language)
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
		if row.change == nil {
			if state.language == "ru" {
				state.language = "en"
			} else {
				state.language = "ru"
			}
			state.options.Language = state.language
			state.notice = state.t("Language of the terminal: %s", state.t("English"))
			return state, nil
		}
		patch := row.change(settings)
		if patch.OnlyLocalhost != nil && !*patch.OnlyLocalhost && !settings.AdminTokenSet {
			state.confirm = &confirmState{
				title:  state.t("Allow access from the local network?"),
				detail: []string{state.t("No password is set: any device on your local network will get full control of Multidex — apps, settings, the agent and the Quardexus account in your profile. Continue only on a network you trust.")},
				action: "open-network", letter: true,
			}
			return state, nil
		}
		return state.saveHostSettings(patch)
	case "r":
		return state, state.refreshWorkspace()
	}
	return state, nil
}

func (state model) saveHostSettings(patch HostSettingsPatch) (tea.Model, tea.Cmd) {
	state.workspaceLoading = true
	workspace := state.options.Workspace
	return state, state.command(func(ctx context.Context) tea.Msg {
		err := workspace.SaveHostSettings(ctx, patch)
		return workspaceActionMsg{action: "host-settings", err: err}
	})
}

// settingsCount is the number of lines the selection can stand on.
func (state model) settingsCount() int {
	count := len(settingsRows(state.workspace.Host, state.language))
	if _, ok := state.mcpWorkspace(); ok {
		count += len(mcpSettingsRows(state.mcpSettings, state.language))
	}
	return count
}

type settingsRow struct {
	label   string
	detail  string
	current string
	change  func(HostSettings) HostSettingsPatch // nil for the language of this terminal
}

func settingsRows(host HostSettings, language string) []settingsRow {
	text := func(english string) string { return terminalText(language, english) }
	state := func(enabled bool) string { return model{language: language}.onOff(enabled) }
	policy := model{language: language}.policyLabel(host.BusPolicyMode)
	opposite := func(enabled bool) *bool { enabled = !enabled; return &enabled }
	return []settingsRow{
		{
			label: text("Start modules with the host"), detail: text("Starts the modules marked for autostart when the host starts."),
			current: state(host.AutostartModules), change: func(host HostSettings) HostSettingsPatch {
				return HostSettingsPatch{AutostartModules: opposite(host.AutostartModules)}
			},
		},
		{
			label: text("Only localhost"), detail: text("Only programs on this computer can reach the host."),
			current: state(host.OnlyLocalhost), change: func(host HostSettings) HostSettingsPatch {
				return HostSettingsPatch{OnlyLocalhost: opposite(host.OnlyLocalhost)}
			},
		},
		{
			label: text("What modules may call"), detail: text("How far the functions of one module are open to another."),
			current: policy, change: func(host HostSettings) HostSettingsPatch {
				modes := []string{"open", "declared", "grants"}
				return HostSettingsPatch{BusPolicyMode: &modes[(max(0, slices.Index(modes, host.BusPolicyMode))+1)%len(modes)]}
			},
		},
		{
			label: text("Open the browser"), detail: text("Opens the interface in the default browser when a host without a window starts."),
			current: state(host.OpenBrowser), change: func(host HostSettings) HostSettingsPatch {
				return HostSettingsPatch{OpenBrowser: opposite(host.OpenBrowser)}
			},
		},
		{
			label: text("Language"), detail: text("Changes this terminal only."),
			current: text("English"),
		},
	}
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
			state.input = &inputState{kind: inputStoreURL, title: state.t("Store address"), value: []rune(state.workspace.Sharing.DefaultStoreURL)}
		case "l", "r":
			return state, state.loadRemoteCatalog()
		case "enter", " ":
			if state.installing != "" {
				state.notice = state.t("Installing %s", state.installing)
				return state, nil
			}
			if state.remoteSelected >= 0 && state.remoteSelected < len(state.remotePackages) && !state.remoteLoading {
				return state.installRemote(state.remotePackages[state.remoteSelected], RemoteSourceDecision{})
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
	case "r":
		return state, state.refreshWorkspace()
	case "enter", " ":
		sharing := state.workspace.Sharing
		switch state.sharingSelected {
		case 0:
			enabled := !sharing.Enabled
			return state.saveSharingSettings(SharingSettingsPatch{Enabled: &enabled})
		case 1:
			state.input = &inputState{kind: inputStoreURL, title: state.t("Store address"), value: []rune(sharing.DefaultStoreURL)}
		default:
			index := state.sharingSelected - 2
			if index >= 0 && index < len(sharing.Apps) {
				app := sharing.Apps[index]
				if !app.Archived {
					state.lastError = state.t("This module has no saved package to share")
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

func (state model) saveSharingSettings(patch SharingSettingsPatch) (tea.Model, tea.Cmd) {
	state.workspaceLoading = true
	workspace := state.options.Workspace
	return state, state.command(func(ctx context.Context) tea.Msg {
		err := workspace.SaveSharingSettings(ctx, patch)
		return workspaceActionMsg{action: "sharing-settings", err: err}
	})
}

func (state model) installRemote(pkg RemotePackage, decision RemoteSourceDecision) (tea.Model, tea.Cmd) {
	workspace := state.options.Workspace
	return state, state.install("remote-install", pkg.Name, emptyAs(pkg.DisplayName, pkg.Name), "", func(ctx context.Context, target string) error {
		return workspace.InstallRemotePackage(ctx, pkg, decision, target)
	})
}

func (state model) decideApproval(id string, allow bool) tea.Cmd {
	workspace, ok := state.agentWorkspace()
	if !ok {
		return nil
	}
	notice := state.t("Refused")
	if allow {
		notice = state.t("Allowed")
	}
	return state.command(func(ctx context.Context) tea.Msg {
		return agentActionMsg{notice: notice, err: workspace.DecideBusApproval(ctx, id, allow)}
	})
}

func (state model) handleChoiceKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	choice := *state.choice
	if key.String() == "esc" {
		state.choice = nil
		return state, nil
	}
	if index := strings.Index("123456789", key.String()); len(key.String()) == 1 && index >= 0 && index < len(choice.options) {
		state.choice = nil
		return state, state.install(choice.action, choice.name, choice.title, choice.options[index].Target, choice.run)
	}
	return state, nil
}

func (state model) handleConfirmKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	confirm := state.confirm
	switch pressed := key.String(); pressed {
	case "up", "k", "down", "j", "pgup", "pgdown":
		lines, room := state.confirmDetail()
		step := scrollStep(pressed)
		if pressed == "up" || pressed == "k" || pressed == "pgup" {
			step = -step
		}
		moved := *confirm
		moved.scroll = clamp(moved.scroll+step, 0, max(0, len(lines)-room))
		state.confirm = &moved
	case "n", "esc":
		state.confirm = nil
		switch {
		case confirm.action == "module-action":
			return state, state.declineAction(confirm.value)
		case confirm.action == "approval" && pressed == "n":
			return state, state.decideApproval(confirm.name, false)
		}
		return state, nil
	case "o":
		if confirm.action != "remote-trust-install" {
			return state, nil
		}
		state.confirm = nil
		return state.installRemote(confirm.remote, RemoteSourceDecision{Action: "install_once", Pubkey: confirm.source.Pubkey,
			Fingerprint: confirm.source.Fingerprint, CandidateSHA256: confirm.source.CandidateSHA256})
	case "y", "enter":
		if confirm.letter && pressed != "y" {
			return state, nil
		}
		state.confirm = nil
		switch confirm.action {
		case "approval":
			return state, state.decideApproval(confirm.name, true)
		case "open-network":
			open := false
			return state.saveHostSettings(HostSettingsPatch{OnlyLocalhost: &open})
		case "delete-conversation":
			agent, ok := state.agentWorkspace()
			if !ok {
				return state, nil
			}
			return state, state.command(func(ctx context.Context) tea.Msg {
				return agentDeletedMsg{id: confirm.name, err: agent.DeleteConversation(ctx, confirm.name)}
			})
		}
		if confirm.action == "module-action" {
			next, command, _ := state.runAction(confirm.value)
			return next, command
		}
		workspace := state.options.Workspace
		if confirm.action == "remote-trust-install" {
			return state.installRemote(confirm.remote, RemoteSourceDecision{Action: "trust_and_install", Pubkey: confirm.source.Pubkey,
				Fingerprint: confirm.source.Fingerprint, CandidateSHA256: confirm.source.CandidateSHA256})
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
				return moduleManagementActionMsg{module: confirm.name, action: "prune", detail: state.t("Old versions deleted: %d", deleted)}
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
					return moduleManagementActionMsg{module: confirm.name, action: "version", err: errors.New(state.t("This host does not manage the Library."))}
				})
			}
			state.begin(confirm.name, moduleBusy{action: "version"})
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
			return state, state.install("install", confirm.name, filepath.Base(confirm.name), "", func(ctx context.Context, target string) error {
				return workspace.TrustAndInstallPackage(ctx, confirm.name, confirm.trust, target)
			})
		}
	}
	return state, nil
}
