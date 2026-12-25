// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/quardexus/dexus/consolekit"
	"github.com/quardexus/dexus/server"
	"github.com/quardexus/multidex/internal/consoletext"
	"golang.org/x/term"
)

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
	programOptions := keyboardInput()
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
	capture := &terminalLogWriter{lines: make(chan string, 64), sink: safeLogSink(previousLog)}
	log.SetOutput(capture)
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		capture.forward(watchCtx, program.Send)
	}()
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
	<-logDone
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
	mu    sync.Mutex
	lines chan string
	sink  io.Writer
}

// Write never waits for the screen. While a module owns the terminal nobody
// reads its messages, and everything in the host writes through this log.
func (writer *terminalLogWriter) Write(p []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.sink != nil {
		_, _ = writer.sink.Write(p)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(p)), "\n") {
		if line = consoletext.Line(line, 500); line != "" {
			select {
			case writer.lines <- line:
			default:
			}
		}
	}
	return len(p), nil
}

func (writer *terminalLogWriter) forward(ctx context.Context, send func(tea.Msg)) {
	for {
		select {
		case line := <-writer.lines:
			send(hostLogMsg{line: line})
		case <-ctx.Done():
			return
		}
	}
}
