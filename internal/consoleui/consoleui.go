// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Package consoleui is the Multidex composition terminal. It owns the terminal
// while active, contains untrusted process output, and joins Dexus module
// control with Multidex providers, settings, sharing, and package workflows.
package consoleui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/quardexus/dexus/consolekit"
	"github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/consoletext"
	"golang.org/x/term"
)

const (
	tabOverview = iota
	tabLogs
	tabDetails
	tabConfig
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
	tabs      = []string{"Overview", "Logs", "Details", "Config", "Group", "Versions", "API access"}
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

// Options configures the shared terminal host.
type Options struct {
	Title     string
	Version   string
	AltScreen bool
	// Language controls this terminal instance only. Browser language remains
	// browser-owned because the backend has no shared locale persistence.
	Language  string
	Context   context.Context
	Workspace Workspace
}

// LoadedHost is returned by a Loader after the embedding application has
// finished its potentially slow startup work. Version can be discovered at
// load time and overrides an empty Options.Version.
type LoadedHost struct {
	Engine    *server.Server
	Version   string
	Workspace Workspace
}

// Loader runs while the first-screen logo and progress animation are already
// visible. report is safe to call from the loader goroutine.
type Loader func(context.Context, func(string)) (LoadedHost, error)

// Startup lets an embedding host begin the animated console before its
// existing synchronous initialization path runs. Complete hands the ready
// engine to the same Bubble Tea program and then waits until the operator
// exits, so there is no alternate-screen teardown or startup flicker.
type Startup struct {
	updates   chan string
	result    chan loadMsg
	activated chan struct{}
	done      chan error
	once      sync.Once
	settled   chan struct{}
	outcome   error
}

// Begin starts a console program immediately. The caller may continue its
// normal startup work, call Report for explicit phase labels, and finally call
// Complete or Fail exactly once.
func Begin(options Options) *Startup {
	startup := &Startup{
		updates: make(chan string, 32), result: make(chan loadMsg, 1),
		activated: make(chan struct{}), done: make(chan error, 1),
		settled: make(chan struct{}),
	}
	go func() {
		err := RunWithLoader(options, func(ctx context.Context, report func(string)) (LoadedHost, error) {
			close(startup.activated)
			for {
				select {
				case status := <-startup.updates:
					report(status)
				case result := <-startup.result:
					return result.host, result.err
				case <-ctx.Done():
					return LoadedHost{}, ctx.Err()
				}
			}
		})
		startup.done <- err
	}()
	// Do not let the host race its first startup logs against terminal capture.
	select {
	case <-startup.activated:
	case <-time.After(2 * time.Second):
	}
	return startup
}

func (startup *Startup) Report(status string) {
	if startup == nil || strings.TrimSpace(status) == "" {
		return
	}
	select {
	case startup.updates <- status:
	default:
	}
}

func (startup *Startup) Complete(host LoadedHost) error {
	return startup.finish(loadMsg{host: host, done: true})
}

func (startup *Startup) Fail(err error) error {
	if err == nil {
		err = fmt.Errorf("startup failed")
	}
	return startup.finish(loadMsg{err: err, done: true})
}

// finish hands the loader its single result and then reports what the console
// program itself did. The result channel is buffered and written exactly once,
// so the hand-off never blocks even when the operator has already left the
// console; the program's own error is then the authoritative outcome, and any
// repeat caller observes that same settled value instead of racing for it.
func (startup *Startup) finish(result loadMsg) error {
	if startup == nil {
		return result.err
	}
	startup.once.Do(func() {
		startup.result <- result
		startup.outcome = <-startup.done
		close(startup.settled)
	})
	<-startup.settled
	return startup.outcome
}

const (
	EnvConsole  = consolekit.EnvConsole
	EnvRenderer = consolekit.EnvRenderer
)

func EnableModuleEnvironment() { consolekit.EnableEnvironment() }

type tickMsg time.Time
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

type loadRunner struct {
	lifecycle *runLifecycle
	loader    Loader
	events    chan loadMsg
	once      sync.Once
}

func (runner *loadRunner) wait() tea.Cmd {
	run := func(ctx context.Context) tea.Msg {
		runner.once.Do(func() {
			runner.lifecycle.startTask(func(ctx context.Context) {
				report := func(status string) {
					status = strings.TrimSpace(status)
					if status == "" {
						return
					}
					select {
					case runner.events <- loadMsg{status: status}:
					case <-ctx.Done():
					default:
					}
				}
				host, err := runner.loader(ctx, report)
				select {
				case runner.events <- loadMsg{host: host, err: err, done: true}:
				case <-ctx.Done():
				}
			})
		})
		select {
		case event := <-runner.events:
			return event
		case <-ctx.Done():
			return loadMsg{err: ctx.Err(), done: true}
		}
	}
	return runner.lifecycle.command(run)
}

// runLifecycle owns every asynchronous console command. A command may begin
// only while the lifecycle is accepting work; Stop closes that admission gate
// before cancellation, so WaitGroup.Add can never race Wait.
type runLifecycle struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	stopped bool
	workers sync.WaitGroup
}

func newRunLifecycle(parent context.Context) *runLifecycle {
	ctx, cancel := context.WithCancel(parent)
	return &runLifecycle{ctx: ctx, cancel: cancel}
}

func (lifecycle *runLifecycle) begin() bool {
	if lifecycle == nil {
		return false
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.stopped {
		return false
	}
	lifecycle.workers.Add(1)
	return true
}

func (lifecycle *runLifecycle) command(run func(context.Context) tea.Msg) tea.Cmd {
	if run == nil {
		return nil
	}
	return func() tea.Msg {
		if !lifecycle.begin() {
			return nil
		}
		defer lifecycle.workers.Done()
		return run(lifecycle.ctx)
	}
}

func (lifecycle *runLifecycle) startTask(run func(context.Context)) {
	if run == nil || !lifecycle.begin() {
		return
	}
	go func() {
		defer lifecycle.workers.Done()
		run(lifecycle.ctx)
	}()
}

func (lifecycle *runLifecycle) Stop() {
	if lifecycle == nil {
		return
	}
	lifecycle.mu.Lock()
	if !lifecycle.stopped {
		lifecycle.stopped = true
		lifecycle.cancel()
	}
	lifecycle.mu.Unlock()
}

func (lifecycle *runLifecycle) Wait() {
	if lifecycle != nil {
		lifecycle.workers.Wait()
	}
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

	workspace        WorkspaceSnapshot
	workspaceLoaded  bool
	workspaceLoading bool
	settingsSelected int
	sharingSelected  int
	sharingPane      int
	remoteSelected   int
	remotePackages   []RemotePackage
	remoteLoading    bool
	providerSelected     int
	providerPane         int
	showOfflineProviders bool
	language             string
	moduleFilter         string
	moduleConsoleInfo    map[string]ModuleConsoleInfo
	mcpSettings          MCPSettingsSnapshot
	mcpLoaded            bool
	agent                agentState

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

// Run owns the current terminal until the user presses q or Ctrl+C.
func Run(engine *server.Server, options Options) error {
	return RunWithLoader(options, func(_ context.Context, report func(string)) (LoadedHost, error) {
		report("Preparing Library console")
		return LoadedHost{Engine: engine, Version: options.Version}, nil
	})
}

// RunWithLoader starts rendering before slow host initialization begins and
// transitions to the console without releasing the alternate screen.
func RunWithLoader(options Options, loader Loader) error {
	if loader == nil {
		return fmt.Errorf("consoleui: nil loader")
	}
	if options.Title == "" {
		options.Title = "DEXUS"
	}
	ctx := options.Context
	if ctx == nil {
		ctx = context.Background()
	}
	lifecycle := newRunLifecycle(ctx)
	runCtx := lifecycle.ctx
	EnableModuleEnvironment()
	syncColorProfile()
	var loadedEngineMu sync.Mutex
	var loadedEngine *server.Server
	originalLoader := loader
	loader = func(ctx context.Context, report func(string)) (LoadedHost, error) {
		host, err := originalLoader(ctx, report)
		if host.Engine != nil {
			loadedEngineMu.Lock()
			loadedEngine = host.Engine
			loadedEngineMu.Unlock()
		}
		return host, err
	}
	runner := &loadRunner{lifecycle: lifecycle, loader: loader, events: make(chan loadMsg, 32)}
	initial := model{
		options: options, loader: runner, async: lifecycle,
		phase: phaseLoading, follow: true, loadStatus: "Starting",
		language: normalizeTerminalLanguage(options.Language),
	}
	programOptions := []tea.ProgramOption{}
	if options.AltScreen {
		programOptions = append(programOptions, tea.WithAltScreen())
	}
	programOptions = append(programOptions, tea.WithContext(runCtx))
	program := tea.NewProgram(initial, programOptions...)

	// Windows never signals a resize on its own; see watchWindowSize.
	watchCtx, stopResizeWatch := context.WithCancel(runCtx)
	resizeDone := make(chan struct{})
	go func() {
		defer close(resizeDone)
		watchWindowSize(watchCtx, program.Send, stdoutWindowSize)
	}()

	previousLog := log.Writer()
	capture := &terminalLogWriter{send: program.Send, sink: safeLogSink(previousLog)}
	log.SetOutput(capture)
	// Restore global process state even when Bubble Tea exits through an error
	// or context cancellation. These defers also make future early returns safe.
	defer log.SetOutput(previousLog)
	defer func() {
		loadedEngineMu.Lock()
		engine := loadedEngine
		loadedEngineMu.Unlock()
		if engine != nil {
			engine.SetConsoleMode(false)
		}
	}()
	final, err := program.Run()
	// Bubble Tea does not join Cmd goroutines when its renderer exits. Close the
	// command admission gate, cancel every operation, and join them before host
	// state or the process-wide log writer is restored.
	lifecycle.Stop()
	stopResizeWatch()
	<-resizeDone
	lifecycle.Wait()
	if finalModel, ok := final.(model); ok {
		if finalModel.loadError != nil {
			return finalModel.loadError
		}
	}
	return err
}

func safeLogSink(previous io.Writer) io.Writer {
	if file, ok := previous.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		// Writing to the terminal the TUI owns would corrupt its screen.
		return nil
	}
	// Every other writer keeps receiving host logs: a host normally reaches its
	// log file through a fan-out writer, and dropping those writes would leave a
	// terminal session with no persistent log at all.
	return previous
}

type terminalLogWriter struct {
	mu   sync.Mutex
	send func(tea.Msg)
	sink io.Writer
}

func (writer *terminalLogWriter) Write(p []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.sink != nil {
		_, _ = writer.sink.Write(p)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(p)), "\n") {
		line = consoletext.Line(line, 500)
		if line != "" && writer.send != nil {
			writer.send(hostLogMsg{line: line})
		}
	}
	return len(p), nil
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
		}
		return state, state.tick()
	case interfaceReadyMsg:
		state.phase = phaseReady
		return state, state.refreshWorkspace()
	case failureExitMsg:
		return state.quit()
	case loadMsg:
		if !message.done {
			state.loadStatus = consoletext.Line(message.status, 160)
			return state, state.loader.wait()
		}
		if message.err != nil {
			state.phase, state.loadError = phaseFailed, message.err
			state.loadStatus = "Startup failed"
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
		state.loadStatus = "Linking console workspace"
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
		state.setResult(message.err, successfulAction(message.action, message.module))
		if state.engine != nil {
			state.replaceModules(state.engine.ListModules())
			state.clearCompletedModuleAction()
		}
	case consoleExitMsg:
		state.setResult(message.err, "Module CLI closed")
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
		if state.hasAgentWorkspace() && !state.agent.loaded {
			state.agent.loaded = true
			return state, tea.Batch(state.refreshAgentScreen(), state.refreshMCPSettings())
		}
	case agentCatalogMsg:
		if message.err != nil {
			state.lastError = message.err.Error()
		} else {
			state.agent.catalog = message.catalog
		}
	case agentConvsMsg:
		if message.err != nil {
			state.lastError = message.err.Error()
		} else {
			state.agent.conversations = message.items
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
		if message.ev.unsent != "" && state.agent.composer == "" {
			state.agent.composer = message.ev.unsent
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
	case moduleConsoleInfoMsg:
		if message.err == nil {
			if state.moduleConsoleInfo == nil {
				state.moduleConsoleInfo = make(map[string]ModuleConsoleInfo)
			}
			state.moduleConsoleInfo[message.module] = message.info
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
		return state, tea.Exec(process, func(err error) tea.Msg { return consoleExitMsg{err: err} })
	case mcpSettingsMsg:
		if message.err == nil {
			state.mcpSettings, state.mcpLoaded = message.snapshot, true
		}
	case workspaceActionMsg:
		state.workspaceLoading = false
		state.setResult(message.err, successfulWorkspaceAction(message.action))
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
			state.setResult(nil, "There are no old versions of "+message.module+" to delete")
			break
		}
		state.confirm = &confirmState{
			title: fmt.Sprintf("Delete %d old archived version(s) of %s (%s)? The active version and the newest in each channel stay.",
				len(message.preview.Delete), message.module, formatBytes(message.preview.Size)),
			action: "prune-versions", name: message.module, prune: message.preview.Delete,
		}
		state.lastError, state.notice = "", ""
	case moduleManagementActionMsg:
		if message.err != nil && message.input != nil {
			state.input = message.input
			state.input.errorText = message.err.Error()
		}
		success := successfulModuleManagementAction(message.action, message.module)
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
		state.setResult(message.err, "Provider settings saved")
		if message.err == nil {
			return state, state.refreshWorkspace()
		}
	case packageMsg:
		var remoteTrust *RemoteTrustRequiredError
		if errors.As(message.err, &remoteTrust) {
			identity := remoteTrust.Trust
			prefix := "Trust source"
			if identity.KeyChanged {
				prefix = "SOURCE KEY CHANGED — trust"
			}
			state.confirm = &confirmState{
				title: fmt.Sprintf("%s %s (%s), publisher %s (%s)?", prefix,
					emptyAs(identity.Name, "unknown"), identity.Fingerprint,
					emptyAs(identity.AuthorAccountLabel, emptyAs(plainPublisherName(identity.AuthorName), "unknown")), identity.AuthorFingerprint),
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
				title:  fmt.Sprintf("Trust %s (%s) and install?", emptyAs(identity.AccountLabel, emptyAs(plainPublisherName(identity.AuthorName), "this author")), identity.Fingerprint),
				action: "trust-install", name: message.name, trust: identity,
			}
			state.lastError, state.notice = "", ""
			break
		}
		state.setResult(message.err, successfulAction(message.action, message.name))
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
			return state, state.refreshWorkspace()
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
		state.notice = fmt.Sprintf("Remote catalog loaded · %d packages", len(message.packages))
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
	case "host-settings":
		return "Platform settings applied"
	case "sharing-settings":
		return "Sharing settings applied"
	case "shared-app":
		return "App sharing updated"
	case "provider-activate":
		return "Built-in model activation started"
	case "provider-unload":
		return "Built-in model unloaded"
	case "remote-install":
		return "Remote package installed"
	default:
		return "Settings updated"
	}
}

func successfulAction(action, name string) string {
	switch action {
	case "start":
		return name + " start requested"
	case "stop":
		return name + " stop requested"
	case "autostart":
		return name + " autostart updated"
	case "install":
		return "Package installed"
	case "uninstall":
		return name + " uninstalled"
	case "delete-provider":
		return "Provider removed"
	case "remote-install":
		return name + " installed from remote store"
	default:
		return action + " complete"
	}
}

func successfulModuleManagementAction(action, name string) string {
	switch action {
	case "config":
		return name + " configuration saved"
	case "group":
		return name + " group updated"
	case "version":
		return name + " version activated"
	case "consent-allow":
		return name + " API capability allowed"
	case "consent-deny":
		return name + " API capability denied"
	default:
		return successfulAction(action, name)
	}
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
	state.modules = next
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
	out := make([]server.ModuleInfo, 0, len(state.modules))
	for _, m := range state.modules {
		if strings.Contains(strings.ToLower(m.Name), q) || strings.Contains(strings.ToLower(m.Status), q) {
			out = append(out, m)
		}
	}
	return out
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
			cw, okCW := state.moduleConsoleWorkspace()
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

func (state *model) startProviderForm(provider Provider) {
	state.providerForm = &providerForm{provider: provider}
	field := providerFields[0]
	state.input = &inputState{kind: inputAuthor, title: providerFieldTitle(provider, 0), value: []rune(providerFieldValue(provider, 0)), secret: field.secret}
}

func (state model) handleInputKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	input := state.input
	if !input.cursorReady {
		input.cursor, input.cursorReady = len(input.value), true
	}
	input.cursor = clamp(input.cursor, 0, len(input.value))
	switch key.String() {
	case "esc", "ctrl+c":
		state.input = nil
		return state, nil
	case "backspace":
		if input.cursor > 0 {
			input.value = append(input.value[:input.cursor-1], input.value[input.cursor:]...)
			input.cursor--
		}
		return state, nil
	case "delete":
		if input.cursor < len(input.value) {
			input.value = append(input.value[:input.cursor], input.value[input.cursor+1:]...)
		}
		return state, nil
	case "left", "ctrl+b":
		input.cursor = max(0, input.cursor-1)
		return state, nil
	case "right", "ctrl+f":
		input.cursor = min(len(input.value), input.cursor+1)
		return state, nil
	case "home", "ctrl+a":
		input.cursor = inputLineStart(input.value, input.cursor)
		return state, nil
	case "end", "ctrl+e":
		input.cursor = inputLineEnd(input.value, input.cursor)
		return state, nil
	case "up":
		if input.multiline {
			input.cursor = moveInputCursorVertical(input.value, input.cursor, -1)
		}
		return state, nil
	case "down":
		if input.multiline {
			input.cursor = moveInputCursorVertical(input.value, input.cursor, 1)
		}
		return state, nil
	case "ctrl+u":
		input.value, input.cursor = nil, 0
		return state, nil
	case "tab":
		if input.multiline {
			input.insert([]rune("  "))
		}
		return state, nil
	case "ctrl+s":
		if input.multiline {
			return state.submitInput()
		}
		return state, nil
	case "enter":
		if input.multiline {
			input.insert([]rune{'\n'})
			return state, nil
		}
		return state.submitInput()
	default:
		if len(key.Runes) > 0 && !key.Alt {
			if len(string(input.value))+len(string(key.Runes)) > 1<<20 {
				input.errorText = "Input is limited to 1 MiB"
				return state, nil
			}
			input.insert(key.Runes)
		}
		return state, nil
	}
}

func (input *inputState) insert(value []rune) {
	input.value = append(input.value, make([]rune, len(value))...)
	copy(input.value[input.cursor+len(value):], input.value[input.cursor:len(input.value)-len(value)])
	copy(input.value[input.cursor:], value)
	input.cursor += len(value)
	input.errorText = ""
}

func inputLineStart(value []rune, cursor int) int {
	for cursor > 0 && value[cursor-1] != '\n' {
		cursor--
	}
	return cursor
}

func inputLineEnd(value []rune, cursor int) int {
	for cursor < len(value) && value[cursor] != '\n' {
		cursor++
	}
	return cursor
}

func moveInputCursorVertical(value []rune, cursor, direction int) int {
	start := inputLineStart(value, cursor)
	column := cursor - start
	if direction < 0 {
		if start == 0 {
			return cursor
		}
		previousEnd := start - 1
		previousStart := inputLineStart(value, previousEnd)
		return min(previousEnd, previousStart+column)
	}
	end := inputLineEnd(value, cursor)
	if end == len(value) {
		return cursor
	}
	nextStart := end + 1
	return min(inputLineEnd(value, nextStart), nextStart+column)
}

func (state model) submitInput() (tea.Model, tea.Cmd) { //nolint:gocyclo
	input := state.input
	text := strings.TrimSpace(string(input.value))
	switch input.kind {
	case inputInstall:
		if text == "" {
			input.errorText = "Package path is empty"
			return state, nil
		}
		state.input = nil
		workspace := state.options.Workspace
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.InstallPackage(ctx, text)
			return packageMsg{action: "install", name: text, err: err}
		})
	case inputAuthor:
		state.input = nil
		workspace := state.options.Workspace
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SetAuthorName(ctx, text)
			return providerMsg{err: err}
		})
	case inputStoreURL:
		if text == "" {
			input.errorText = "Store URL is empty"
			return state, nil
		}
		state.input = nil
		sharing := state.workspace.Sharing
		sharing.DefaultStoreURL = text
		workspace := state.options.Workspace
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SaveSharingSettings(ctx, sharing)
			return workspaceActionMsg{action: "sharing-settings", err: err}
		})
	case inputModuleSearch:
		state.moduleFilter = text
		state.selected = 0
		state.input = nil
		return state, nil
	case inputMCPPort:
		port, err := strconv.Atoi(text)
		if err != nil || port < 0 || port > 65535 {
			input.errorText = "Port must be between 0 and 65535"
			return state, nil
		}
		state.input = nil
		if mw, ok := state.mcpWorkspace(); ok {
			return state, state.command(func(ctx context.Context) tea.Msg {
				if err := mw.SaveMCPSettings(ctx, MCPSettingsPatch{MCPPort: &port}); err != nil {
					return agentActionMsg{err: err}
				}
				snap, err := mw.MCPSettings(ctx)
				return mcpSettingsMsg{snapshot: snap, err: err}
			})
		}
		return state, nil
	case inputDebugPort:
		port, err := strconv.Atoi(text)
		if err != nil || port < 0 || port > 65535 {
			input.errorText = "Port must be between 0 and 65535"
			return state, nil
		}
		state.input = nil
		if mw, ok := state.mcpWorkspace(); ok {
			return state, state.command(func(ctx context.Context) tea.Msg {
				if err := mw.SaveMCPSettings(ctx, MCPSettingsPatch{DebugPort: &port}); err != nil {
					return agentActionMsg{err: err}
				}
				snap, err := mw.MCPSettings(ctx)
				return mcpSettingsMsg{snapshot: snap, err: err}
			})
		}
		return state, nil
	case inputModuleConfig:
		workspace, managed := state.managementWorkspace()
		if !managed || input.name == "" {
			input.errorText = "Module configuration is unavailable"
			return state, nil
		}
		var config ModuleConfig
		decoder := json.NewDecoder(strings.NewReader(string(input.value)))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&config); err != nil {
			input.errorText = "Invalid module config JSON: " + err.Error()
			return state, nil
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			input.errorText = "Module config must contain exactly one JSON object"
			return state, nil
		}
		if config.Env == nil {
			config.Env = map[string]string{}
		}
		// The trusted snapshot, not editable JSON, defines which keys are
		// secret. Values remain write-only and the backend preserves them.
		if existing, loaded := state.moduleManagement[input.name]; loaded {
			config.SecretEnvKeys = append([]string(nil), existing.Config.SecretEnvKeys...)
			for _, key := range config.SecretEnvKeys {
				delete(config.Env, key)
			}
		}
		state.input = nil
		restore := *input
		return state, state.command(func(ctx context.Context) tea.Msg {
			err := workspace.SaveModuleConfig(ctx, input.name, config)
			return moduleManagementActionMsg{module: input.name, action: "config", input: &restore, err: err}
		})
	case inputVersionExport:
		exporter, ok := state.options.Workspace.(VersionExportWorkspace)
		if !ok || input.name == "" || input.aux == "" {
			input.errorText = "Version export is unavailable"
			return state, nil
		}
		if text == "" {
			input.errorText = "Export path is empty"
			return state, nil
		}
		state.input = nil
		restore := *input
		return state, state.command(func(ctx context.Context) tea.Msg {
			var path string
			var err error
			if aware, ok := state.options.Workspace.(ChannelVersionExportWorkspace); ok {
				path, err = aware.ExportModuleVersionChannel(ctx, input.name, input.aux, input.channel, text)
			} else {
				path, err = exporter.ExportModuleVersion(ctx, input.name, input.aux, text)
			}
			return moduleManagementActionMsg{module: input.name, action: "export", detail: "Exported " + path, input: &restore, err: err}
		})
	}
	return state, nil
}

var providerFields = []struct {
	name   string
	secret bool
}{
	{"Name", false}, {"Type (openai, anthropic, or ollama)", false}, {"Base URL", false},
	{"Default model", false}, {"API key (empty keeps saved key)", true},
	{"Extra headers JSON (empty keeps saved values)", true},
	{"Max tokens (0 = provider default)", false}, {"Timeout seconds (0 = unlimited)", false},
}

func (state model) handleProviderFormKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	form := state.providerForm
	if state.input == nil {
		field := providerFields[form.step]
		state.input = &inputState{kind: inputAuthor, title: providerFieldTitle(form.provider, form.step), value: []rune(providerFieldValue(form.provider, form.step)), secret: field.secret}
		return state, nil
	}
	// Provider forms reuse the editor but commit each field locally.
	switch key.String() {
	case "esc", "ctrl+c":
		state.input, state.providerForm = nil, nil
		return state, nil
	case "backspace":
		if len(state.input.value) > 0 {
			state.input.value = state.input.value[:len(state.input.value)-1]
		}
	case "ctrl+u":
		state.input.value = nil
	case "enter":
		if err := setProviderField(&form.provider, form.step, strings.TrimSpace(string(state.input.value))); err != nil {
			state.lastError = err.Error()
			return state, nil
		}
		state.input = nil
		form.step++
		if form.step >= len(providerFields) {
			state.providerForm = nil
			workspace, provider := state.options.Workspace, form.provider
			return state, state.command(func(ctx context.Context) tea.Msg {
				saved, err := workspace.SaveProvider(ctx, provider)
				return providerMsg{provider: saved, err: err}
			})
		}
		next := providerFields[form.step]
		state.input = &inputState{
			kind: inputAuthor, title: providerFieldTitle(form.provider, form.step),
			value: []rune(providerFieldValue(form.provider, form.step)), secret: next.secret,
		}
	default:
		if len(key.Runes) > 0 && !key.Alt {
			state.input.value = append(state.input.value, key.Runes...)
		}
	}
	state.providerForm = form
	return state, nil
}

func providerFieldValue(provider Provider, step int) string {
	switch step {
	case 0:
		return provider.Name
	case 1:
		return provider.Type
	case 2:
		return provider.BaseURL
	case 3:
		return provider.Model
	case 6:
		return strconv.Itoa(provider.MaxTokens)
	case 7:
		return strconv.Itoa(provider.TimeoutSeconds)
	default:
		return ""
	}
}

func setProviderField(provider *Provider, step int, text string) error {
	switch step {
	case 0:
		provider.Name = text
	case 1:
		provider.Type = strings.ToLower(strings.TrimSpace(text))
		if provider.Type != "openai" && provider.Type != "anthropic" && provider.Type != "ollama" {
			return fmt.Errorf("provider type must be openai, anthropic, or ollama")
		}
	case 2:
		provider.BaseURL = text
	case 3:
		provider.Model = text
	case 4:
		provider.APIKey = text
	case 5:
		headers, err := parseExtraHeaders(text)
		if err != nil {
			return err
		}
		provider.ExtraHeaders = headers
	case 6:
		value, err := strconv.Atoi(text)
		if err != nil {
			return fmt.Errorf("max tokens must be a number")
		}
		provider.MaxTokens = value
	case 7:
		value, err := strconv.Atoi(text)
		if err != nil {
			return fmt.Errorf("timeout must be a number")
		}
		provider.TimeoutSeconds = value
	}
	return nil
}

func providerFieldTitle(provider Provider, step int) string {
	title := providerFields[step].name
	if step == 5 && len(provider.HeaderKeys) > 0 {
		title += "; saved names: " + strings.Join(provider.HeaderKeys, ", ")
	}
	return title
}

func parseExtraHeaders(text string) (map[string]string, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	if len(text) > 64*1024 {
		return nil, fmt.Errorf("extra headers JSON is too large")
	}
	var headers map[string]string
	decoder := json.NewDecoder(strings.NewReader(text))
	if err := decoder.Decode(&headers); err != nil {
		return nil, fmt.Errorf("invalid extra headers JSON: %w", err)
	}
	if headers == nil {
		return nil, fmt.Errorf("extra headers must be a JSON object")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("extra headers must contain exactly one JSON object")
	}
	if len(headers) > 64 {
		return nil, fmt.Errorf("extra headers are limited to 64 fields")
	}
	for name, value := range headers {
		if !validHeaderName(name) {
			return nil, fmt.Errorf("invalid extra header name %q", name)
		}
		if len(value) > 8192 || containsUnsafeHeaderValue(value) {
			return nil, fmt.Errorf("invalid value for extra header %q", name)
		}
	}
	return headers, nil
}

func validHeaderName(name string) bool {
	if name == "" || len(name) > 256 {
		return false
	}
	for _, char := range []byte(name) {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' ||
			strings.ContainsRune("!#$%&'*+-.^_`|~", rune(char)) {
			continue
		}
		return false
	}
	return true
}

func containsUnsafeHeaderValue(value string) bool {
	for _, char := range []byte(value) {
		if char == '\t' || char >= 0x20 && char != 0x7f {
			continue
		}
		return true
	}
	return false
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
			cw, ok := state.moduleConsoleWorkspace()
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
			if info, ok := state.moduleConsoleInfo[module.Name]; ok && info.ProtocolVersion == "1.1" {
				cli = cyan.Render("C11")
			} else {
				cli = cyan.Render("CLI")
			}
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

func buildLogo(title string) []string {
	letters := map[rune][]string{
		'A': {" ███ ", "█   █", "█   █", "█████", "█   █", "█   █", "█   █"},
		'D': {"████ ", "█   █", "█   █", "█   █", "█   █", "█   █", "████ "},
		'E': {"█████", "█    ", "█    ", "████ ", "█    ", "█    ", "█████"},
		'I': {"█████", "  █  ", "  █  ", "  █  ", "  █  ", "  █  ", "█████"},
		'L': {"█    ", "█    ", "█    ", "█    ", "█    ", "█    ", "█████"},
		'M': {"█   █", "██ ██", "█ █ █", "█   █", "█   █", "█   █", "█   █"},
		'N': {"█   █", "██  █", "██  █", "█ █ █", "█  ██", "█  ██", "█   █"},
		'R': {"████ ", "█   █", "█   █", "████ ", "█ █  ", "█  █ ", "█   █"},
		'S': {" ████", "█    ", "█    ", " ███ ", "    █", "    █", "████ "},
		'T': {"█████", "  █  ", "  █  ", "  █  ", "  █  ", "  █  ", "  █  "},
		'U': {"█   █", "█   █", "█   █", "█   █", "█   █", "█   █", " ███ "},
		'X': {"█   █", "█   █", " █ █ ", "  █  ", " █ █ ", "█   █", "█   █"},
	}
	rows := make([]string, 7)
	for _, character := range title {
		glyph, ok := letters[character]
		if !ok {
			continue
		}
		for row := range rows {
			if rows[row] != "" {
				rows[row] += " "
			}
			rows[row] += glyph[row]
		}
	}
	if strings.TrimSpace(strings.Join(rows, "")) == "" {
		return []string{title}
	}
	for index := range rows {
		rows[index] = cyan.Render(rows[index])
	}
	return rows
}

func box(content string, width, height int) string {
	width, height = max(1, width), max(1, height)
	if width < 3 || height < 3 {
		return fitBlock(content, width, height)
	}
	innerHeight := height - 2
	lines := strings.Split(content, "\n")
	content = fill(lines, innerHeight)
	return lipgloss.NewStyle().Width(width-2).Height(height-2).
		MaxWidth(width).MaxHeight(height).Border(lipgloss.RoundedBorder()).
		BorderForeground(border).Padding(0, 1).Render(content)
}

func row(label, text string, width int) string {
	labelWidth := clamp(width/3, 6, 13)
	valueWidth := max(1, width-labelWidth-1)
	return dim.Render(padCells(consoletext.Line(label+":", labelWidth), labelWidth)) + " " + value.Render(consoletext.Line(text, valueWidth))
}

func fill(lines []string, height int) string {
	height = max(0, height)
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func fitStyledLine(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if ansi.StringWidth(text) <= width {
		return text
	}
	return ansi.Truncate(text, width, "")
}

func padCells(text string, width int) string {
	length := ansi.StringWidth(text)
	if length >= width {
		return fitStyledLine(text, width)
	}
	return text + strings.Repeat(" ", width-length)
}

func fitBlock(content string, width, height int) string {
	lines := strings.Split(content, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for index := range lines {
		lines[index] = fitStyledLine(lines[index], width)
	}
	return strings.Join(lines, "\n")
}

func centerBlock(lines []string, width, height int) string {
	if height <= 0 || width <= 0 {
		return ""
	}
	if len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	top := max(0, (height-len(lines))/2)
	out := make([]string, 0, height)
	for index := 0; index < top; index++ {
		out = append(out, "")
	}
	for _, line := range lines {
		line = fitStyledLine(line, width)
		left := max(0, (width-ansi.StringWidth(line))/2)
		out = append(out, strings.Repeat(" ", left)+line)
	}
	for len(out) < height {
		out = append(out, "")
	}
	return strings.Join(out, "\n")
}

func joinScreen(width, height int, header, body, footer string) string {
	parts := []string{fitStyledLine(header, width)}
	if height > 1 {
		parts = append(parts, fitBlock(body, width, max(0, height-2)))
	}
	if height > 2 {
		parts = append(parts, fitStyledLine(footer, width))
	}
	return fitBlock(strings.Join(parts, "\n"), width, height)
}

func formatDuration(duration time.Duration) string {
	return fmt.Sprintf("%02d:%02d:%02d", int(duration.Hours()), int(duration.Minutes())%60, int(duration.Seconds())%60)
}

func formatBytes(size int64) string {
	if size <= 0 {
		return "—"
	}
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	value, suffix := float64(size)/1024, "KiB"
	if value >= 1024 {
		value, suffix = value/1024, "MiB"
	}
	if value >= 1024 {
		value, suffix = value/1024, "GiB"
	}
	return fmt.Sprintf("%.1f %s", value, suffix)
}

func onOff(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

func emptyAs(text, fallback string) string {
	if strings.TrimSpace(text) == "" {
		return fallback
	}
	return text
}

func clamp(value, low, high int) int {
	if high < low {
		return low
	}
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
