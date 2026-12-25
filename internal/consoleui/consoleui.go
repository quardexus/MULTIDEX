// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package consoleui is the Multidex composition terminal. It owns the terminal
// while active, contains untrusted process output, and joins Dexus module
// control with Multidex providers, settings, sharing, and package workflows.
package consoleui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/consoletext"
)

const (
	tabOverview = iota
	tabActions
	tabLogs
	tabDetails
	tabConfig // the panes from here on belong to the host's Library management
	tabGroup
	tabVersions
	tabPermissions
)

const (
	screenModules = iota
	screenAgent
	screenProviders
	screenSharing
	screenSettings
)

const (
	providerList = iota
	providerIdentity
)

const (
	phaseLoading = iota
	phaseInterface
	phaseReady
	phaseFailed
)

var (
	cyan      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	selected  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	dim       = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	running   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("82"))
	failed    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196"))
	warning   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	value     = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	border    = lipgloss.Color("238")
	help      = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	activeTab = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39")).Underline(true)
	magenta   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("213"))
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type tickMsg time.Time
type workspaceDueMsg struct{}

type interfaceReadyMsg struct{}

type failureExitMsg struct{}

type consoleExitMsg struct{ err error }

type hostLogMsg struct{ line string }

type loadMsg struct {
	status string
	host   LoadedHost
	err    error
	done   bool
}

type actionMsg struct {
	module string
	action string
	err    error
}

type workspaceMsg struct {
	snapshot WorkspaceSnapshot
	err      error
}

type workspaceActionMsg struct {
	action string
	err    error
}

type moduleManagementMsg struct {
	module      string
	snapshot    ModuleManagement
	err         error
	actionError string
	generation  uint64
}

type modulePrunePreviewMsg struct {
	module  string
	preview ModulePrunePreview
	err     error
}

type moduleManagementActionMsg struct {
	module string
	action string
	detail string
	input  *inputState
	err    error
}

type remoteCatalogMsg struct {
	packages []RemotePackage
	err      error
}

type providerMsg struct {
	provider Provider
	err      error
}

type packageMsg struct {
	action string
	name   string
	err    error
}

type inputKind int

const (
	inputInstall inputKind = iota
	inputAuthor
	inputStoreURL
	inputModuleConfig
	inputVersionExport
	inputModuleSearch
	inputMCPPort
	inputDebugPort
	inputActionField
)

type inputState struct {
	kind        inputKind
	title       string
	value       []rune
	secret      bool
	multiline   bool
	cursor      int
	cursorReady bool
	errorText   string
	name        string
	aux         string
	channel     string
}

type providerForm struct {
	provider Provider
	step     int
}

type confirmState struct {
	title   string
	action  string
	name    string
	trust   PackageTrust
	remote  RemotePackage
	source  RemoteSourceTrust
	value   string
	channel string
	prune   []ModuleVersionRef
}

type model struct {
	engine  *server.Server
	options Options
	loader  *loadRunner
	async   *runLifecycle
	phase   int

	modules   []server.ModuleInfo
	summaries map[string]ModuleSummary
	order     map[string]int
	selected  int
	tab       int
	logOffset int
	follow    bool
	screen    int
	width     int
	height    int
	frame     int

	loadStatus string
	loadError  error
	lastError  string
	notice     string
	busyModule string
	busyAction string
	quitting   bool

	workspace            WorkspaceSnapshot
	workspaceLoaded      bool
	workspaceLoading     bool
	settingsSelected     int
	sharingSelected      int
	sharingPane          int
	remoteSelected       int
	remotePackages       []RemotePackage
	remoteLoading        bool
	providerSelected     int
	providerPane         int
	showOfflineProviders bool
	language             string
	moduleFilter         string
	mcpSettings          MCPSettingsSnapshot
	mcpLoaded            bool
	agent                agentState

	actions  actionsState
	helpOpen bool
	// summariesLoading keeps the clock tick from asking twice.
	summariesLoading bool

	moduleManagement           map[string]ModuleManagement
	moduleManagementLoading    string
	moduleManagementGeneration uint64
	groupSelected              int
	versionSelected            int
	consentSelected            int

	input        *inputState
	providerForm *providerForm
	confirm      *confirmState
}

func (state model) Init() tea.Cmd { return tea.Batch(state.tick(), state.loader.wait()) }

func (state model) command(run func(context.Context) tea.Msg) tea.Cmd {
	if run == nil {
		return nil
	}
	if state.async != nil {
		return state.async.command(run)
	}
	// Unit-test and standalone model construction still get a valid context;
	// RunWithLoader always installs a lifecycle for production execution.
	return func() tea.Msg { return run(context.Background()) }
}

func (state model) after(delay time.Duration, message func(time.Time) tea.Msg) tea.Cmd {
	return state.command(func(ctx context.Context) tea.Msg {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case now := <-timer.C:
			return message(now)
		case <-ctx.Done():
			return nil
		}
	})
}

func (state model) tick() tea.Cmd {
	return state.after(90*time.Millisecond, func(now time.Time) tea.Msg { return tickMsg(now) })
}

// quit leaves through Bubble Tea itself. The run lifecycle context is also the
// program's external context, so cancelling it here would classify every
// ordinary exit as a killed program: no final render, a kill-path terminal
// restore, and an error from Run that the host reports as a failure.
// RunWithLoader stops the lifecycle once the program has actually finished.
func (state model) quit() (tea.Model, tea.Cmd) {
	state.quitting = true
	return state, tea.Quit
}

func (state model) Update(message tea.Msg) (tea.Model, tea.Cmd) { //nolint:gocyclo
	switch message := message.(type) {
	case tea.WindowSizeMsg:
		state.width = max(1, message.Width)
		state.height = max(1, message.Height)
		return state, nil
	case tickMsg:
		state.frame++
		if state.phase == phaseReady && state.engine != nil {
			state.replaceModules(state.engine.ListModules())
			state.clearCompletedModuleAction()
			return state, tea.Batch(state.tick(), state.followModules())
		}
		return state, state.tick()
	case interfaceReadyMsg:
		state.phase = phaseReady
		state.orderLibrary()
		state.summariesLoading = true
		return state, tea.Batch(state.refreshWorkspace(), state.refreshSummaries())
	case summariesMsg:
		first := state.summaries == nil
		state.summariesLoading = false
		if message.err != nil {
			state.lastError = message.err.Error()
			break
		}
		state.summaries = message.items
		if first {
			state.orderLibrary()
		}
	case actionsMsg:
		state.receiveActions(message)
	case actionResultMsg:
		state.receiveActionResult(message)
	case failureExitMsg:
		return state.quit()
	case loadMsg:
		if !message.done {
			state.loadStatus = consoletext.Line(message.status, 160)
			return state, state.loader.wait()
		}
		if message.err != nil {
			state.phase, state.loadError = phaseFailed, message.err
			state.loadStatus = state.t("Startup failed")
			return state, state.after(1800*time.Millisecond, func(time.Time) tea.Msg { return failureExitMsg{} })
		}
		if message.host.Engine == nil {
			state.phase, state.loadError = phaseFailed, fmt.Errorf("consoleui: loader returned a nil Dexus server")
			return state, state.after(1800*time.Millisecond, func(time.Time) tea.Msg { return failureExitMsg{} })
		}
		state.engine = message.host.Engine
		state.engine.SetConsoleMode(true)
		state.replaceModules(state.engine.ListModules())
		if state.options.Workspace == nil {
			state.options.Workspace = message.host.Workspace
		}
		if state.options.Version == "" {
			state.options.Version = message.host.Version
		}
		state.phase = phaseInterface
		state.loadStatus = "Linking console workspace" // translated where it is shown
		return state, state.after(1100*time.Millisecond, func(time.Time) tea.Msg { return interfaceReadyMsg{} })
	case hostLogMsg:
		// Process logs are retained in the log file and never become layout
		// text during startup. Only explicit Loader.Report stages may update
		// the loading scene; this prevents timestamps and long warning lines
		// from corrupting or shifting the terminal UI.
		if state.phase == phaseReady && containsError(message.line) {
			state.notice = friendlyHostLog(message.line)
		}
	case actionMsg:
		// A successful start/stop handler means the transition was admitted, not
		// necessarily completed. Keep the busy marker until a later runtime
		// snapshot reaches running/stopped (or error).
		if message.err != nil || message.action == "autostart" {
			state.busyModule, state.busyAction = "", ""
		}
		state.setResult(message.err, state.t(successfulAction(message.action), state.title(message.module)))
		if state.engine != nil {
			state.replaceModules(state.engine.ListModules())
			state.clearCompletedModuleAction()
		}
	case consoleExitMsg:
		state.setResult(message.err, "")
		if state.engine != nil {
			state.replaceModules(state.engine.ListModules())
		}
	case workspaceMsg:
		state.workspaceLoading = false
		if message.err != nil {
			state.lastError = message.err.Error()
			break
		}
		state.workspace, state.workspaceLoaded = message.snapshot, true
		state.clampWorkspaceSelections()
		var next []tea.Cmd
		if message.snapshot.Scanning {
			next = append(next, state.after(time.Second, func(time.Time) tea.Msg { return workspaceDueMsg{} }))
		}
		if state.hasAgentWorkspace() && !state.agent.loaded {
			state.agent.loaded = true
			next = append(next, state.refreshAgentScreen(), state.refreshMCPSettings())
		}
		return state, tea.Batch(next...)
	case workspaceDueMsg:
		return state, state.refreshWorkspace()
	case agentCatalogMsg:
		if message.err != nil {
			state.lastError = message.err.Error()
		} else {
			// The catalogue may come back in another order.
			provider, modelName, effort := AgentProviderOption{}, state.currentAgentModel(), state.currentAgentEffort()
			provider, _ = state.currentAgentProvider()
			state.agent.catalog = message.catalog
			if !state.agent.routed || !state.followRoute(provider.ID, modelName, effort) {
				state.settleRoute()
			}
		}
	case agentConvsMsg:
		if message.err != nil {
			state.lastError = message.err.Error()
		} else {
			state.agent.conversations = message.items
			state.agent.convCursor = clamp(state.agent.convCursor, 0, max(0, len(message.items)-1))
			if state.agent.active == nil && len(message.items) > 0 {
				return state, state.loadAgentConversation(message.items[0].ID)
			}
		}
	case agentConvDetailMsg:
		if message.err != nil {
			state.lastError = message.err.Error()
		} else {
			copyDetail := message.detail
			state.agent.active = &copyDetail
			state.settleRoute()
			state.syncPendingQuestion()
		}
	case agentTurnEventMsg:
		if !message.ok {
			state.agent.streaming = false
			state.agent.streamCh = nil
			return state, nil
		}
		if message.ev.Conversation.ID != "" {
			copyDetail := message.ev.Conversation
			state.agent.active = &copyDetail
			state.syncPendingQuestion()
		}
		if message.ev.Err != "" {
			state.lastError = message.ev.Err
		}
		if message.ev.unsent != "" && len(state.agent.composer.value) == 0 {
			state.agent.composer = inputState{value: []rune(message.ev.unsent)}
		}
		if message.ev.Done {
			state.agent.streaming = false
			state.agent.streamCh = nil
			return state, state.refreshAgentScreen()
		}
		return state, waitAgentStreamCmd(state.agent.streamCh)
	case agentActionMsg:
		state.setResult(message.err, message.notice)
		if message.err == nil {
			return state, state.refreshAgentScreen()
		}
	case moduleConsoleReadyMsg:
		state.busyModule, state.busyAction = "", ""
		if message.err != nil {
			state.lastError = message.err.Error()
			break
		}
		process, err := state.engine.ModuleConsole(message.module)
		if err != nil {
			state.lastError = err.Error()
			break
		}
		return state, tea.Exec(terminalProgram{process}, func(err error) tea.Msg { return consoleExitMsg{err: err} })
	case mcpSettingsMsg:
		if message.err == nil {
			state.mcpSettings, state.mcpLoaded = message.snapshot, true
		}
	case workspaceActionMsg:
		state.workspaceLoading = false
		state.setResult(message.err, state.t(successfulWorkspaceAction(message.action)))
		if message.err == nil {
			return state, state.refreshWorkspace()
		}
	case moduleManagementMsg:
		if message.generation != 0 && message.generation != state.moduleManagementGeneration {
			return state, nil
		}
		if state.moduleManagementLoading == message.module {
			state.moduleManagementLoading = ""
		}
		if message.err != nil {
			state.lastError = message.err.Error()
			break
		}
		if state.moduleManagement == nil {
			state.moduleManagement = make(map[string]ModuleManagement)
		}
		state.moduleManagement[message.module] = message.snapshot
		state.clampModuleManagementSelections(message.module)
		state.lastError = message.actionError
	case modulePrunePreviewMsg:
		if message.err != nil {
			state.setResult(message.err, "")
			break
		}
		if len(message.preview.Delete) == 0 {
			state.setResult(nil, state.t("%s has no old versions to delete", state.title(message.module)))
			break
		}
		state.confirm = &confirmState{
			title: state.t("Delete old versions of %s: %d, %s in all? The active one and the newest in each channel stay.",
				state.title(message.module), len(message.preview.Delete), formatBytes(message.preview.Size)),
			action: "prune-versions", name: message.module, prune: message.preview.Delete,
		}
		state.lastError, state.notice = "", ""
	case moduleManagementActionMsg:
		if message.err != nil && message.input != nil {
			state.input = message.input
			state.input.errorText = message.err.Error()
		}
		success := state.t(successfulModuleManagementAction(message.action), state.title(message.module))
		if message.detail != "" {
			success = message.detail
		}
		state.setResult(message.err, success)
		if state.busyModule == message.module && (message.err != nil || message.action == "version") {
			state.busyModule, state.busyAction = "", ""
		}
		if state.engine != nil {
			state.replaceModules(state.engine.ListModules())
			state.clearCompletedModuleAction()
		}
		if message.err == nil || message.action == "version" {
			return state, state.refreshModuleManagement(message.module, state.lastError)
		}
	case providerMsg:
		state.workspaceLoading = false
		state.setResult(message.err, state.t("Provider saved"))
		if message.err == nil {
			return state, state.refreshWorkspace()
		}
	case packageMsg:
		var remoteTrust *RemoteTrustRequiredError
		if errors.As(message.err, &remoteTrust) {
			identity := remoteTrust.Trust
			question := "Trust source %s (%s), publisher %s (%s)?"
			if identity.KeyChanged {
				question = "SOURCE KEY CHANGED — trust %s (%s), publisher %s (%s)?"
			}
			unknown := state.t("unknown")
			state.confirm = &confirmState{
				title: state.t(question,
					emptyAs(identity.Name, unknown), identity.Fingerprint,
					emptyAs(identity.AuthorAccountLabel, emptyAs(plainPublisherName(identity.AuthorName), unknown)), identity.AuthorFingerprint),
				action: "remote-trust-install", name: message.name,
				remote: remoteTrust.Package, source: identity,
			}
			state.lastError, state.notice = "", ""
			break
		}
		var trustRequired *PackageTrustRequiredError
		if errors.As(message.err, &trustRequired) {
			identity := trustRequired.Trust
			state.confirm = &confirmState{
				title:  state.t("Trust %s (%s) and install?", emptyAs(identity.AccountLabel, emptyAs(plainPublisherName(identity.AuthorName), state.t("this publisher"))), identity.Fingerprint),
				action: "trust-install", name: message.name, trust: identity,
			}
			state.lastError, state.notice = "", ""
			break
		}
		state.setResult(message.err, state.t(successfulAction(message.action), state.title(message.name)))
		if message.err == nil {
			if message.action == "remote-install" {
				for index := range state.remotePackages {
					if state.remotePackages[index].Name == message.name {
						state.remotePackages[index].Installed = true
					}
				}
			}
			if state.engine != nil {
				state.replaceModules(state.engine.ListModules())
			}
			state.summariesLoading = true
			return state, tea.Batch(state.refreshWorkspace(), state.refreshSummaries())
		}
	case remoteCatalogMsg:
		state.remoteLoading = false
		if message.err != nil {
			state.lastError = message.err.Error()
			break
		}
		state.remotePackages = message.packages
		state.remoteSelected = clamp(state.remoteSelected, 0, max(0, len(message.packages)-1))
		state.lastError = ""
		state.notice = state.t("Packages in the catalog: %d", len(message.packages))
	case tea.KeyMsg:
		return state.handleKey(message)
	}
	return state, nil
}

func containsError(line string) bool {
	lower := strings.ToLower(line)
	return strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(lower, "warning")
}

func friendlyHostLog(line string) string {
	line = strings.TrimSpace(line)
	parts := strings.SplitN(line, " ", 3)
	if len(parts) == 3 && len(parts[0]) == 10 && strings.Count(parts[0], "/") == 2 && strings.Count(parts[1], ":") == 2 {
		line = parts[2]
	}
	return consoletext.Line(line, 180)
}

func successfulWorkspaceAction(action string) string {
	switch action {
	case "shared-app":
		return "Sharing of the module changed"
	case "provider-activate":
		return "The built-in model is loading"
	case "provider-unload":
		return "The built-in model is unloaded"
	default:
		return "Saved"
	}
}

// The texts below take the title of the module.
func successfulAction(action string) string {
	switch action {
	case "start":
		return "%s is starting"
	case "stop":
		return "%s is stopping"
	case "autostart":
		return "%s: autostart changed"
	case "install":
		return "Installed: %s"
	case "uninstall":
		return "Uninstalled: %s"
	case "delete-provider":
		return "Provider removed"
	case "remote-install":
		return "Installed from the store: %s"
	default:
		return "%s: done"
	}
}

func successfulModuleManagementAction(action string) string {
	switch action {
	case "config":
		return "%s: configuration saved"
	case "group":
		return "%s: moved to the group"
	case "version":
		return "%s: this version is in use now"
	case "consent-allow":
		return "%s: allowed"
	case "consent-deny":
		return "%s: denied"
	default:
		return successfulAction(action)
	}
}

// followModules asks for what is missing about modules that appeared or took
// the place of the open one.
func (state *model) followModules() tea.Cmd {
	commands := []tea.Cmd{}
	if state.missingSummaries() && !state.summariesLoading {
		state.summariesLoading = true
		commands = append(commands, state.refreshSummaries())
	}
	if current, ok := state.current(); ok && state.tab == tabActions && state.actions.module != current.Name {
		commands = append(commands, state.loadActions(current.Name))
	}
	return tea.Batch(commands...)
}

func (state *model) setResult(err error, success string) {
	if err != nil {
		state.lastError, state.notice = err.Error(), ""
	} else {
		state.lastError, state.notice = "", success
	}
}

func (state *model) clampSelection() {
	state.selected = clamp(state.selected, 0, max(0, len(state.visibleModules())-1))
}

// replaceModules preserves the operator's selection by stable alias rather
// than by list position. Installs, version activation, and group updates may
// rebuild or reorder the registry while the terminal is open.
func (state *model) replaceModules(next []server.ModuleInfo) {
	selectedName := ""
	if current, ok := state.current(); ok {
		selectedName = current.Name
	}
	state.modules = state.inOrder(next)
	if selectedName != "" {
		// selected indexes the filtered list the operator sees.
		for index, module := range state.visibleModules() {
			if module.Name == selectedName {
				state.selected = index
				return
			}
		}
	}
	state.clampSelection()
}

func (state *model) clearCompletedModuleAction() {
	if state.busyModule == "" {
		return
	}
	for _, module := range state.modules {
		if module.Name != state.busyModule {
			continue
		}
		complete := module.Status == "error"
		switch state.busyAction {
		case "start":
			complete = complete || module.Status == "running"
		case "stop":
			complete = complete || module.Status == "stopped"
		case "autostart":
			complete = true
		}
		if complete {
			state.busyModule, state.busyAction = "", ""
		}
		return
	}
	// The alias disappeared after uninstall/version replacement; there is no
	// transition left to wait for.
	state.busyModule, state.busyAction = "", ""
}

func (state *model) clampWorkspaceSelections() {
	if len(state.workspace.Providers) == 0 {
		state.providerSelected = 0
	} else {
		state.providerSelected = clamp(state.providerSelected, 0, len(state.workspace.Providers)-1)
		if !state.workspace.Providers[state.providerSelected].Available {
			for index, provider := range state.workspace.Providers {
				if provider.Available {
					state.providerSelected = index
					break
				}
			}
		}
	}
	state.settingsSelected = clamp(state.settingsSelected, 0, max(0, len(settingsRows(state.workspace.Host, state.language))-1))
	state.sharingSelected = clamp(state.sharingSelected, 0, len(state.workspace.Sharing.Apps)+1)
}

func (state *model) clampModuleManagementSelections(name string) {
	snapshot, ok := state.moduleManagement[name]
	if !ok {
		state.groupSelected, state.versionSelected, state.consentSelected = 0, 0, 0
		return
	}
	state.groupSelected = clamp(state.groupSelected, 0, max(0, len(snapshot.Groups)-1))
	for index, group := range snapshot.Groups {
		if group.ID == snapshot.GroupID {
			state.groupSelected = index
			break
		}
	}
	state.versionSelected = clamp(state.versionSelected, 0, max(0, len(snapshot.Versions)-1))
	state.consentSelected = clamp(state.consentSelected, 0, max(0, len(snapshot.Consents)-1))
}

func (state model) visibleModules() []server.ModuleInfo {
	if strings.TrimSpace(state.moduleFilter) == "" {
		return state.modules
	}
	q := strings.ToLower(strings.TrimSpace(state.moduleFilter))
	var named, mentioned []server.ModuleInfo
	for _, m := range state.modules {
		switch {
		case strings.Contains(strings.ToLower(m.Name+"\n"+state.title(m.Name)), q):
			named = append(named, m)
		case strings.Contains(strings.ToLower(m.Status+"\n"+state.summaries[m.Name].Description), q):
			mentioned = append(mentioned, m)
		}
	}
	return append(named, mentioned...)
}

func (state model) current() (server.ModuleInfo, bool) {
	items := state.visibleModules()
	if state.selected < 0 || state.selected >= len(items) {
		return server.ModuleInfo{}, false
	}
	return items[state.selected], true
}

func (state model) refreshWorkspace() tea.Cmd {
	if state.options.Workspace == nil || state.workspaceLoading {
		return nil
	}
	workspace := state.options.Workspace
	return state.command(func(ctx context.Context) tea.Msg {
		snapshot, err := workspace.Snapshot(ctx)
		return workspaceMsg{snapshot: snapshot, err: err}
	})
}

func (state *model) refreshModuleManagement(name string, actionErrors ...string) tea.Cmd {
	workspace, ok := state.options.Workspace.(ModuleManagementWorkspace)
	if !ok || name == "" || (state.moduleManagementLoading != "" && len(actionErrors) == 0) {
		return nil
	}
	state.moduleManagementLoading = name
	state.moduleManagementGeneration++
	generation := state.moduleManagementGeneration
	actionError := ""
	if len(actionErrors) > 0 {
		actionError = actionErrors[0]
	}
	return state.command(func(ctx context.Context) tea.Msg {
		snapshot, err := workspace.ModuleManagement(ctx, name)
		return moduleManagementMsg{module: name, snapshot: snapshot, err: err, actionError: actionError, generation: generation}
	})
}

func (state model) managementWorkspace() (ModuleManagementWorkspace, bool) {
	workspace, ok := state.options.Workspace.(ModuleManagementWorkspace)
	return workspace, ok
}

func (state *model) loadRemoteCatalog() tea.Cmd {
	if state.remoteLoading || state.options.Workspace == nil {
		return nil
	}
	state.remoteLoading = true
	workspace, storeURL := state.options.Workspace, state.workspace.Sharing.DefaultStoreURL
	return state.command(func(ctx context.Context) tea.Msg {
		packages, err := workspace.LoadRemoteCatalog(ctx, storeURL)
		return remoteCatalogMsg{packages: packages, err: err}
	})
}
