// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// cli.go detects locally installed CLI coding agents and drives them as chat
// providers. Detection uses LookPath + `--version` with a short timeout and
// semver extraction, running one non-interactive process per message. A public conversation on Claude Code, Codex CLI or Antigravity CLI
// continues the CLI's own session by the id the host recorded
// (Request.Native, cli_native.go) and sends only the new input; its bootstrap
// and every other call carry the caller's full context. Internal one-call jobs
// run isolated and never join a session.
package inference

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/quardexus/agentkit"
	"github.com/quardexus/agentkit/acpregistry"
)

// CLIAgent describes one detected (or known-but-absent) local coding agent.
type CLIAgent struct {
	ID              string            `json:"id"` // canonical native CLI or ACP Registry ID
	Name            string            `json:"name"`
	Kind            agentkit.Kind     `json:"kind"`
	Surface         agentkit.Surface  `json:"surface"`
	Protocol        agentkit.Protocol `json:"protocol,omitempty"`
	Path            string            `json:"path,omitempty"`
	Version         string            `json:"version,omitempty"`
	Detected        bool              `json:"detected"`
	ModelsSupported bool              `json:"models_supported,omitempty"`
	NativeSessions  bool              `json:"native_sessions,omitempty"`
	// Supported reports whether Multidex can drive this local CLI/ACP agent.
	Supported bool              `json:"supported"`
	Note      string            `json:"note,omitempty"`
	Args      []string          `json:"-"`
	Env       map[string]string `json:"-"`
	// versionMissing: the agent did not tell its version in time.
	versionMissing bool
}

var knownCLIAgents = func() []agentkit.Definition {
	// acpregistry.Definitions() puts claude, agy, codex, cursor first, followed
	// by all deduplicated ACP Registry + ~/.jetbrains/acp.json SurfaceCLI agents.
	defs := acpregistry.Definitions()
	filtered := make([]agentkit.Definition, 0, len(defs))
	for _, d := range defs {
		if isRetiredCLIProvider(d.ID) || d.Surface != agentkit.SurfaceCLI {
			continue
		}
		filtered = append(filtered, d)
	}
	return filtered
}()

// underEnv remains as a small compatibility helper for callers and tests that
// construct host-local fallback paths. The production catalog itself lives in
// agentkit and uses PathCandidate so it stays portable across operating systems.
func underEnv(env string, parts ...string) []string {
	base := os.Getenv(env)
	if base == "" {
		return nil
	}
	return []string{filepath.Join(append([]string{base}, parts...)...)}
}

var (
	cliDetectMu    sync.Mutex
	cliDetectKnown map[string]CLIAgent
	cliDetections  int              // how often cliDetectKnown was replaced
	cliFirstSearch *cliSearch       // until its result is in cliDetectKnown
	cliLooking     bool             // for the agents absent last time
	cliLookedAt    time.Time        // when that ended
	probeCLIAgent  = detectCLIAgent // replaced only by tests
)

// cliSearch is the first detection of the process. Everybody who asks while it
// runs shares it, and nobody who leaves can end it for the others.
type cliSearch struct {
	done  chan struct{}
	found []CLIAgent // as soon as they are known, still without versions
}

// firstSearch is called with cliDetectMu held.
func firstSearch() *cliSearch {
	if cliFirstSearch == nil {
		cliFirstSearch = &cliSearch{done: make(chan struct{})}
		go cliFirstSearch.run()
	}
	return cliFirstSearch
}

func (search *cliSearch) run() {
	defer close(search.done)
	ctx, folders := context.Background(), readProgramFolders()
	found := folders.detect(ctx, nil, func(ctx context.Context, k agentkit.Definition) CLIAgent {
		k.VersionArgs = nil
		return probeCLIAgent(ctx, k)
	})
	cliDetectMu.Lock()
	search.found = found
	cliDetectMu.Unlock()
	absent := map[string]CLIAgent{}
	for _, agent := range found {
		if !agent.Detected {
			absent[agent.ID] = agent
		}
	}
	agents := folders.detect(ctx, absent, probeCLIAgent)
	cliDetectMu.Lock()
	defer cliDetectMu.Unlock()
	if cliFirstSearch = nil; cliDetectKnown == nil {
		cliDetectKnown = indexCLIAgents(agents)
	}
}

// CLIAgentsFound returns at once what is known about the agents. Until the
// first detection ends, complete is false and entries or versions are missing.
// While looking is true, one that was absent may still be added.
func CLIAgentsFound() (agents []CLIAgent, complete, looking bool) {
	cliDetectMu.Lock()
	defer cliDetectMu.Unlock()
	if cliDetectKnown == nil {
		return firstSearch().found, false, false
	}
	return orderedCLIAgents(cliDetectKnown), true, cliLooking
}

// awaitFirstSearch returns what is known when it ends, or when ctx does.
func awaitFirstSearch(ctx context.Context) []CLIAgent {
	cliDetectMu.Lock()
	var done chan struct{}
	if cliDetectKnown == nil {
		done = firstSearch().done
	}
	cliDetectMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	agents, _, _ := CLIAgentsFound()
	return agents
}

// DetectCLIAgents fully re-probes every known agent — version subprocesses
// included — and replaces what is known. The explicit environment refresh goes
// through Registry.RefreshCLIAgents, which also settles what its probes covered.
func DetectCLIAgents(ctx context.Context) []CLIAgent {
	return storeCLIDetection(detectCLIAgents(ctx, nil))
}

// storeCLIDetection replaces the detection cache with a full detection.
func storeCLIDetection(agents []CLIAgent) []CLIAgent {
	cliDetectMu.Lock()
	cliDetectKnown = indexCLIAgents(agents)
	cliDetections++
	cliDetectMu.Unlock()
	return agents
}

// cliDetection is the detection cache as it is, nil before the first
// detection. The map is replaced, never mutated: callers read it unlocked.
func cliDetection() map[string]CLIAgent {
	cliDetectMu.Lock()
	defer cliDetectMu.Unlock()
	return cliDetectKnown
}

const cliLookFresh = 3 * time.Second

// LookAgainForCLIAgents searches behind the caller for agents absent last time: one may have been installed since.
func LookAgainForCLIAgents() {
	cliDetectMu.Lock()
	defer cliDetectMu.Unlock()
	if cliDetectKnown == nil || cliLooking || time.Since(cliLookedAt) < cliLookFresh {
		return
	}
	cliLooking = true
	known, detections := cliDetectKnown, cliDetections
	go func() {
		agents := detectCLIAgents(context.Background(), known)
		cliDetectMu.Lock()
		defer cliDetectMu.Unlock()
		cliLooking, cliLookedAt = false, time.Now()
		if cliDetections == detections { // a refresh knows more
			cliDetectKnown = indexCLIAgents(agents)
		}
	}()
}

func indexCLIAgents(agents []CLIAgent) map[string]CLIAgent {
	idx := make(map[string]CLIAgent, len(agents))
	for _, a := range agents {
		idx[a.ID] = a
	}
	return idx
}

// CLIAgentsSnapshot returns the last detection result with no scanning at
// all — not even the file stats for absent agents. Safe for callers that only
// need what the picker already shows (provider save/reload, session
// creation): the first calls in the process wait for the first detection, so
// the snapshot is never empty-by-accident.
func CLIAgentsSnapshot(ctx context.Context) []CLIAgent {
	return awaitFirstSearch(ctx)
}

// orderedCLIAgents lists the detected entries in the picker order.
func orderedCLIAgents(known map[string]CLIAgent) []CLIAgent {
	out := make([]CLIAgent, 0, len(knownCLIAgents))
	for _, k := range knownCLIAgents {
		if a, ok := known[k.ID]; ok {
			out = append(out, a)
		}
	}
	return out
}

// detectCLIAgents probes PATH (and known install paths) for every known
// agent. Agents present in reuse as detected are returned as-is, skipping
// both the lookup and the version probe.
func detectCLIAgents(ctx context.Context, reuse map[string]CLIAgent) []CLIAgent {
	return detectCLIAgentsWith(ctx, reuse, probeCLIAgent)
}

func detectCLIAgentsWith(ctx context.Context, reuse map[string]CLIAgent, detect func(context.Context, agentkit.Definition) CLIAgent) []CLIAgent {
	known := maps.Clone(reuse)
	maps.DeleteFunc(known, func(_ string, agent CLIAgent) bool { return !agent.Detected })
	return readProgramFolders().detect(ctx, known, detect)
}

// detect probes at the same time all known agents that are not in known: the
// version probe of one of them can take seconds.
func (folders programFolders) detect(ctx context.Context, known map[string]CLIAgent, detect func(context.Context, agentkit.Definition) CLIAgent) []CLIAgent {
	out := make([]CLIAgent, len(knownCLIAgents))
	var probes sync.WaitGroup
	for i, k := range knownCLIAgents {
		if agent, ok := known[k.ID]; ok {
			out[i] = agent
			continue
		}
		probes.Go(func() { out[i] = detect(ctx, folders.locate(k)) })
	}
	probes.Wait()
	return out
}

// detectCLIAgent probes one known agent: its executable and its version.
func detectCLIAgent(ctx context.Context, k agentkit.Definition) CLIAgent {
	installation := agentkit.Detect(ctx, k)
	return CLIAgent{
		ID: installation.ID, Name: installation.DisplayName, Kind: installation.Kind,
		Surface: installation.Surface, Protocol: installation.Protocol,
		Path: installation.Path, Version: installation.Version,
		Detected:        installation.Detected,
		ModelsSupported: agentkit.SupportsInstallationModelDiscovery(installation),
		NativeSessions:  agentkit.SupportsNativeSessions(k.Kind) || installation.Protocol == agentkit.ProtocolACP,
		Supported:       supportsLocalCLI(k.ID),
		Note:            installation.Note,
		Args:            installation.Args,
		Env:             installation.Env,
		versionMissing:  installation.Detected && installation.Version == "" && len(k.VersionArgs) > 0,
	}
}

// reprobeCLIAgents probes the named agents again with detect and stores in the
// detection cache only those whose probe reported a version, returning them.
// An agent whose probe came back without one (cancelled, timed out, or racing
// an update that is still replacing its executable) keeps its cached entry, so
// a failed probe never erases a version detected earlier. With no cache yet the
// next snapshot runs the full first detection instead.
func reprobeCLIAgents(ctx context.Context, ids []string, detect func(context.Context, agentkit.Definition) CLIAgent) map[string]CLIAgent {
	confirmed := make(map[string]CLIAgent, len(ids))
	for _, k := range knownCLIAgents {
		if !slices.Contains(ids, k.ID) {
			continue
		}
		if a := detect(ctx, k); a.Detected && a.Version != "" {
			confirmed[k.ID] = a
		}
	}
	if len(confirmed) == 0 {
		return confirmed
	}
	cliDetectMu.Lock()
	defer cliDetectMu.Unlock()
	if cliDetectKnown == nil {
		return map[string]CLIAgent{}
	}
	// Snapshot readers iterate the map after unlocking: replace, never mutate.
	next := maps.Clone(cliDetectKnown)
	maps.Copy(next, confirmed)
	cliDetectKnown = next
	return confirmed
}

func supportsLocalCLI(id string) bool {
	if isRetiredCLIProvider(id) {
		return false
	}
	switch id {
	case "claude", "agy", "codex", "cursor":
		return true
	default:
		return isKnownACPAgent(id)
	}
}

// cliProvider drives one detected agent for one chat session.
type cliProvider struct {
	dispatchRecorder
	kind      string // canonical native CLI or ACP Registry ID
	name      string
	path      string
	version   string // detected CLI version; selects version-dependent flags
	protocol  agentkit.Protocol
	acpArgs   []string
	acpEnv    map[string]string
	model     string // explicit native model/alias; empty keeps the CLI default
	effort    string
	sessionID string // claude conversation id
	threadID  string // codex thread id (from thread.started, used for resume)
	started   bool   // claude: whether --session-id was already used
	workDir   string
	// commandContext is overridden only by process-level tests. Production
	// providers always use exec.CommandContext directly.
	commandContext func(context.Context, string, ...string) *exec.Cmd
	// retryWait replaces only the bounded startup backoff in process tests.
	retryWait func(context.Context, time.Duration) error
	// codexAppStart replaces the owned app-server only in transport tests.
	codexAppStart nativeCodexStarter
	// Shared by the registry so resolving the next call keeps its live runtime.
	codexPool *codexAppPool
	// removeIsolationArtifact is overridden only to exercise cleanup failures.
	removeIsolationArtifact func(string) error
	// recheckVersion confirms a version too old for a managed AGY turn against
	// the executable as it is now (Registry.recheckCLIVersion).
	recheckVersion func(context.Context) string

	// progress is installed by Registry around one call. CLI agents report
	// native context compaction and bounded retry waits; counters stay unknown.
	progressMu sync.RWMutex
	progress   func(GenerationProgress)

	// reasoning is installed by Registry around one call so ACP agents can
	// stream agent_thought_chunk deltas into the collapsible Thinking UI.
	reasoningMu sync.RWMutex
	reasoning   func(string)
}

var _ progressReporter = (*cliProvider)(nil)
var _ reasoningReporter = (*cliProvider)(nil)

func (p *cliProvider) setProgressSink(sink func(GenerationProgress)) {
	p.progressMu.Lock()
	p.progress = sink
	p.progressMu.Unlock()
}

func (p *cliProvider) reportProgress(progress GenerationProgress) {
	p.progressMu.RLock()
	sink := p.progress
	p.progressMu.RUnlock()
	if sink != nil {
		sink(progress)
	}
}

func (p *cliProvider) setReasoningSink(sink func(string)) {
	p.reasoningMu.Lock()
	p.reasoning = sink
	p.reasoningMu.Unlock()
}

func (p *cliProvider) reportReasoning(delta string) {
	if delta == "" {
		return
	}
	p.reasoningMu.RLock()
	sink := p.reasoning
	p.reasoningMu.RUnlock()
	if sink != nil {
		sink(delta)
	}
}

// compactionProgress turns a CLI agent's own context-compaction signal into
// ProgressPhaseCompacting and returns to the ordinary (thinking) phase once
// the agent moves on. Repeated signals, such as keep-alives, report once.
type compactionProgress struct {
	report     func(GenerationProgress)
	compacting bool
	// occurred records that the CLI compacted its own context during the
	// call, including a compaction it reported only once it had finished.
	occurred bool
}

func (c *compactionProgress) set(compacting bool) {
	if c == nil {
		return
	}
	c.occurred = c.occurred || compacting
	if c.report == nil || c.compacting == compacting {
		return
	}
	c.compacting = compacting
	progress := GenerationProgress{}
	if compacting {
		progress.Phase = ProgressPhaseCompacting
	}
	c.report(progress)
}

// finished records a compaction the CLI reported only after it completed.
func (c *compactionProgress) finished() {
	if c != nil {
		c.occurred = true
	}
}

const agySafeCommandLineUTF16 = 30_000

// Keep a safety margin below Antigravity's observed per-message clipping near
// 192,000 bytes (also reproduced with CLI 1.4.1). This is a transport budget,
// not the selected model's token context window. Never silently lose input.
const agyMaxPromptBytes = 180_000

// AntigravityIntakeBytes is the host's safe one-message transport budget. The
// native conversation can accumulate context through multiple delta messages.
const AntigravityIntakeBytes = agyMaxPromptBytes

type agyInvocation struct {
	args       []string
	stdin      string
	streamJSON bool
}

// buildAgyInvocation preserves agy's established -p/text behavior while the
// complete escaped Windows command line is comfortably below CreateProcess's
// 32,767 UTF-16-unit limit. Larger transcripts use agy's documented NDJSON
// stdin protocol, so the prompt is absent from argv on every platform.
func buildAgyInvocation(path, fullPrompt string) (agyInvocation, error) {
	if err := validateAntigravityIntake(fullPrompt); err != nil {
		return agyInvocation{}, err
	}
	base := []string{"--sandbox", "--dangerously-skip-permissions", "--print-timeout", "24h"}
	shortArgs := append(append([]string{}, base...), "-p", fullPrompt)
	if windowsCommandLineUpperBoundUTF16(path, shortArgs) < agySafeCommandLineUTF16 {
		return agyInvocation{args: shortArgs}, nil
	}

	input := struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}{Event: "user"}
	input.Message.Content = fullPrompt
	payload, err := json.Marshal(input)
	if err != nil {
		return agyInvocation{}, fmt.Errorf("encode stream input: %w", err)
	}
	args := append(append([]string{}, base...),
		"--input-format", "stream-json", "--output-format", "stream-json")
	return agyInvocation{args: args, stdin: string(payload) + "\n", streamJSON: true}, nil
}

// windowsCommandLineUpperBoundUTF16 deliberately overestimates Go's Windows
// argv escaping: any UTF-16 code unit can at worst be doubled while quoting a
// backslash/quote run, plus quotes and separators. The same deterministic
// boundary is used on other platforms so the transport has portable tests.
func windowsCommandLineUpperBoundUTF16(path string, args []string) int {
	total := 1 // terminating NUL
	add := func(value string) {
		total += 2*utf16CodeUnits(value) + 3 // quotes plus separator
	}
	add(path)
	for _, arg := range args {
		add(arg)
	}
	return total
}

func utf16CodeUnits(value string) int {
	units := 0
	for _, r := range value {
		units++
		if r > 0xffff {
			units++
		}
	}
	return units
}

func newCLIProvider(a CLIAgent, workDir string) *cliProvider {
	return &cliProvider{
		kind: a.ID, name: a.Name, path: a.Path, version: a.Version,
		protocol: a.Protocol, acpArgs: a.Args, acpEnv: a.Env,
		sessionID: newUUID(), workDir: workDir,
	}
}

// managedAgyVersion is the version a managed AGY turn is judged by: the
// detected one, rechecked against the executable when it is too old to pin
// the turn, since AGY may have updated itself after it was detected.
func (p *cliProvider) managedAgyVersion(ctx context.Context) string {
	if agyAcceptsSessionSettings(p.version) || p.recheckVersion == nil {
		return p.version
	}
	return p.recheckVersion(ctx)
}

func (p *cliProvider) Label() string { return p.name }

// AGY intake handles need the original message boundaries. Each CLI still
// receives its established role-merged wire; the adapter owns that projection.
func (p *cliProvider) preservesMessageBlocks() {}

// Stream drives one headless turn of a CLI agent. For Claude Code it recovers
// from a taken session id: the first attempt collides when an earlier turn
// already registered the id — a first turn that errored (a usage limit, a
// canceled call) still created the session — or when a lingering process holds
// the lock. A single retry resumes the existing session instead of re-creating
// it, which is the correct recovery in both cases.
func (p *cliProvider) Stream(ctx context.Context, system string, msgs []Message, onDelta func(string)) (string, error) {
	return p.stream(ctx, system, msgs, onDelta, cliStreamPolicy{})
}

type cliStreamPolicy struct {
	managedTools bool
	lockTools    bool // Request.LockNativeTools
	isolation    CLIIsolationPolicy
	structured   *StructuredOutput
}

func (p *cliProvider) stream(ctx context.Context, system string, msgs []Message, onDelta func(string), policy cliStreamPolicy) (string, error) {
	if len(msgs) == 0 {
		return "", fmt.Errorf("no message to send")
	}
	if p.protocol == agentkit.ProtocolACP {
		return p.runACPStream(ctx, system, msgs, onDelta, policy)
	}
	if p.kind != "agy" {
		msgs = mergeConsecutiveRoles(msgs)
	}
	streamDelta := onDelta
	if policy.structured != nil {
		// Internal structured jobs publish only a validated, complete result,
		// after process exit and all deferred isolation cleanup have succeeded.
		streamDelta = nil
	}
	reply, err := p.runCLI(ctx, system, msgs, streamDelta, false, policy)
	if policy.structured != nil {
		if err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("%s: %w", p.name, err)
		}
		if p.kind == "codex" {
			reply, err = normalizeCodexStructuredResult(*policy.structured, reply)
		} else {
			err = validateStructuredResult(*policy.structured, reply)
		}
		if err != nil {
			return "", fmt.Errorf("%s: structured-output: %w", p.name, err)
		}
		if onDelta != nil {
			onDelta(reply)
		}
		return reply, nil
	}
	if err != nil && policy.isolation == "" && !isDispatchRecordError(err) && p.kind == "claude" && isSessionInUse(err) {
		// A process abandoned by a canceled turn may still be releasing its
		// lock; give it a moment, but never past this turn's deadline.
		select {
		case <-ctx.Done():
			return reply, err
		case <-time.After(400 * time.Millisecond):
		}
		reply, err = p.runCLI(ctx, system, msgs, onDelta, true, policy)
	}
	return reply, err
}

// isSessionInUse matches Claude Code's "Session ID <id> is already in use"
// failure. It is an operational collision on the local session store, never a
// modelling error, so it is recovered here rather than surfaced to the model.
func isSessionInUse(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "already in use")
}

// claudePrintArgs keeps Claude Code strictly in the role of a text inference
// provider. Multidex owns source access, edits, shell execution and approval
// through the caller; Claude's native tools cannot safely ask for
// permission in the ordinary headless stream. Native OnQuestion calls install
// a separate SDK bridge which allows only clarification questions.
// dontAsk is a defence-in-depth backstop for any non-built-in tool contributed
// by local Claude configuration: a headless turn must fail closed, never wait
// forever for an invisible confirmation.
func claudePrintArgs(sessionID string, resume bool) []string {
	args := claudePrintFlags()
	if resume {
		return append(args, "--resume", sessionID)
	}
	return append(args, "--session-id", sessionID)
}

// claudePrintFlags is the print-mode provider role without its session
// addressing, which the caller appends.
func claudePrintFlags() []string {
	return []string{
		"-p",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
		"--tools", "",
		"--permission-mode", "dontAsk",
	}
}

func claudeIsolatedArgs(system string) []string {
	// The provider object can be reused by an injected factory. Generate the
	// native identity here so isolation remains per call rather than per object.
	args := claudePrintArgs(newUUID(), false)
	identity := append([]string(nil), args[len(args)-2:]...)
	args = append(args[:len(args)-2],
		"--safe-mode",
		"--strict-mcp-config",
		"--permission-prompts", "none",
		"--no-session-persistence",
		"--system-prompt", system,
	)
	return append(args, identity...)
}

// Stage labels retain the wrapped cause, including native exit codes.
func cliStageError(stage string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", stage, err)
}

func (p *cliProvider) runCLI(ctx context.Context, system string, msgs []Message, onDelta func(string), forceResume bool, policy cliStreamPolicy) (_ string, resultErr error) {
	if p.kind == "agy" && policy.managedTools && policy.isolation == "" {
		// Multidex owns tool execution. AGY has no tools-off switch, so managed
		// replies use its reviewed structured sandbox, never native auto-approval.
		policy.isolation = CLIIsolationFreshStructured
	}
	var args []string
	var prompt string
	var instructionPath string
	var schemaPath string
	var isolatedCodexHome string
	var isolatedEnvironment map[string]string
	agyStreamJSON := false
	removeArtifact := removeCLIIsolationArtifact
	if p.removeIsolationArtifact != nil {
		removeArtifact = p.removeIsolationArtifact
	}
	workDir := p.workDir
	if policy.isolation != "" {
		if !validCLIIsolation(Request{Provider: "cli:" + p.kind, CLIIsolation: policy.isolation, StructuredOutput: policy.structured, ManagedTools: policy.managedTools}) {
			return "", fmt.Errorf("%s: unsupported CLI isolation policy %q", p.name, policy.isolation)
		}
		isolatedDir, err := os.MkdirTemp("", "multidex-cli-worker-*")
		if err != nil {
			return "", fmt.Errorf("%s: launch: create isolated working directory: %w", p.name, err)
		}
		if err := protectCLIIsolationPath(isolatedDir, true); err != nil {
			cleanupErr := removeArtifact(isolatedDir)
			return "", fmt.Errorf("%s: launch: protect isolated working directory: %w", p.name, errors.Join(err, cleanupErr))
		}
		defer func() {
			if err := removeArtifact(isolatedDir); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("%s: cleanup isolated working directory: %w", p.name, err))
			}
		}()
		workDir = isolatedDir
		var schema []byte
		if policy.structured != nil {
			if err := validateStructuredOutput(*policy.structured); err != nil {
				return "", err
			}
			schema = policy.structured.Schema
			if p.kind == "codex" {
				schema, err = codexStructuredSchema(*policy.structured)
				if err != nil {
					return "", err
				}
			}
		} else if p.kind == "agy" {
			schema = []byte(agyResponseSchema)
		}
		if schema != nil {
			schemaPath = filepath.Join(workDir, "response-schema.json")
			if err := os.WriteFile(schemaPath, schema, 0600); err != nil {
				return "", fmt.Errorf("%s: create response schema: %w", p.name, err)
			}
		}
	}
	switch p.kind {
	case "claude":
		// Non-interactive print mode; the conversation lives in Claude Code's
		// own session store, resumed by id on every turn after the first. Partial
		// stream events make both the reply and its estimated throughput visible
		// while Claude is still working. Native CLI tools are deliberately absent:
		// source and runtime operations belong to the caller.
		resume := policy.isolation == "" && (p.started || forceResume)
		if policy.isolation != "" {
			args = claudeIsolatedArgs(system)
			if policy.structured != nil {
				args = append(args, "--json-schema", string(policy.structured.Schema))
			}
			prompt = initialCLIPrompt("", msgs)
			// The isolated one-call job supplies its root through the supported
			// system-prompt slot and never joins a native session transcript.
		} else if resume {
			args = claudePrintArgs(p.sessionID, resume)
			prompt = msgs[len(msgs)-1].Content
		} else {
			args = claudePrintArgs(p.sessionID, resume)
			// A new native session also bootstraps restored or seeded history.
			// Its own store has none of Multidex's earlier messages yet.
			prompt = initialCLIPrompt(system, msgs)
		}
		if policy.managedTools && policy.isolation == "" {
			// The host's root belongs in Claude's system slot. Putting it in a
			// user-message preamble makes the provider reject its own tool policy
			// as an injected instruction. A file also avoids Windows argv limits.
			rootPath, cleanup, err := cliInstructionFile("claude", system, removeArtifact)
			if err != nil {
				return "", fmt.Errorf("%s: launch: prepare instructions: %w", p.name, err)
			}
			defer func() {
				if err := cleanup(); err != nil {
					resultErr = errors.Join(resultErr, fmt.Errorf("%s: cleanup Claude instruction file: %w", p.name, err))
				}
			}()
			instructionPath = rootPath
			args = append(args, "--system-prompt-file", rootPath, "--safe-mode", "--strict-mcp-config", "--permission-prompts", "none")
			if !resume {
				prompt = managedClaudePrompt(msgs)
			}
		}
		if len(messageAttachments(msgs)) != 0 {
			if policy.isolation != "" {
				return "", unsupportedAttachments(p.name, "isolated no-tool jobs cannot read file inputs")
			}
			var cleanup func() error
			var err error
			args, cleanup, err = claudeAttachmentReadArgs(args, msgs, removeArtifact)
			if err != nil {
				return "", fmt.Errorf("%s: launch: prepare file inputs: %w", p.name, err)
			}
			defer func() { resultErr = errors.Join(resultErr, cleanup()) }()
		}
	case "agy":
		if policy.isolation == CLIIsolationFreshStructured {
			inputs, err := prepareAgyAttachmentInputs(ctx, workDir, msgs, nil, removeArtifact)
			if err != nil {
				return "", fmt.Errorf("%s: launch: prepare file inputs: %w", p.name, err)
			}
			defer func() { resultErr = errors.Join(resultErr, inputs.cleanup()) }()
			input := inputs.manifest + transcript(system, inputs.messages)
			if policy.structured == nil {
				input = agyResponseInstructions + input
			}
			invocation, err := buildAgyStructuredInvocation(input, schemaPath, len(messageAttachments(msgs)) != 0, p.managedAgyVersion(ctx))
			if err != nil {
				return "", err
			}
			args, prompt, agyStreamJSON = invocation.args, invocation.stdin, true
			break
		}
		// Without Request.Native, Antigravity is driven stateless: the rolling
		// transcript is resent each turn. Native calls continue a recorded
		// conversation with --conversation <id> (cli_native.go); -c/--continue
		// is never used, since it targets the machine-global "most recent"
		// conversation and could hijack the user's own agy sessions. Ordinary
		// prompts keep the established -p text path; transcripts that could
		// exceed Windows' command-line limit use agy's documented one-message
		// NDJSON stdin protocol.
		// Its default --print-timeout is a silent 5-minute cap that ended
		// long turns with an empty reply; use its explicit 24h print timeout.
		// This native CLI limit is independent of caller cancellation.
		// Tool permissions cannot be prompted for in headless mode — agy
		// auto-denies them and exits with NO output (e.g. any request that
		// makes it fetch a URL). Mirror the Codex setup: auto-approve tools
		// but keep them inside agy's own sandbox.
		invocation, err := buildAgyInvocation(p.path, transcript(system, msgs))
		if err != nil {
			return "", fmt.Errorf("%s: %w", p.name, err)
		}
		args, prompt, agyStreamJSON = invocation.args, invocation.stdin, invocation.streamJSON
	case "codex":
		// codex exec: non-interactive NDJSON events; trailing "-" = prompt on
		// stdin. The conversation lives in Codex's thread store, resumed by
		// the thread id captured from the first run's thread.started event.
		// Read-only sandbox preserves the ordinary runner behavior. Managed
		// turns additionally replace its coding role and remove native shell
		// tools, while retaining provider-native collaboration. This is not a
		// universal security boundary.
		threadID := p.threadID
		if policy.isolation != "" {
			threadID = ""
		}
		args = codexExecArgs(threadID, p.model)
		if policy.isolation != "" {
			codexHome, cleanup, err := prepareCodexIsolationHome(removeArtifact)
			if err != nil {
				return "", fmt.Errorf("%s: launch: %w", p.name, err)
			}
			defer func() {
				if err := cleanup(); err != nil {
					resultErr = errors.Join(resultErr, fmt.Errorf("%s: cleanup isolated Codex home: %w", p.name, err))
				}
			}()
			isolatedCodexHome = codexHome
			isolatedEnvironment = map[string]string{"CODEX_HOME": codexHome}
			args = append(args[:len(args)-1], "--ephemeral", "--ignore-user-config", "--ignore-rules",
				"-c", "project_doc_max_bytes=0", "--disable", "multi_agent", "-C", workDir, "-")
		}
		if policy.managedTools || policy.isolation != "" {
			overrides, cleanup, err := codexManagedArgs(system, removeArtifact)
			if err != nil {
				return "", fmt.Errorf("%s: launch: prepare instructions: %w", p.name, err)
			}
			defer func() {
				if err := cleanup(); err != nil {
					resultErr = errors.Join(resultErr, fmt.Errorf("%s: cleanup Codex instruction file: %w", p.name, err))
				}
			}() // after real process Wait, including launch/cancel failures
			if err := json.Unmarshal([]byte(strings.TrimPrefix(overrides[1], "model_instructions_file=")), &instructionPath); err != nil {
				return "", &dispatchRecordError{err}
			}
			args = append(args[:len(args)-1], overrides...)
			args = append(args, "-")
			system = "" // already supplied in its supported developer-role base slot
		}
		if policy.lockTools {
			args = append(args[:len(args)-1], codexLockOverrides()...)
			if policy.isolation == "" { // an isolated call has these already
				args = append(args, codexUserConfigOff...)
			}
			args = append(args, "-")
		}
		if threadID != "" {
			prompt = msgs[len(msgs)-1].Content
		} else {
			prompt = initialCLIPrompt(system, msgs)
		}
		if policy.structured != nil {
			args = append(args[:len(args)-1], "--output-schema", schemaPath, "-")
		}
	case "cursor":
		// cursor-agent print mode, prompt piped via stdin; stateless, so the
		// rolling transcript is resent each turn.
		args = []string{"-p", "--output-format", "text"}
		prompt = transcript(system, msgs)
	default:
		return "", fmt.Errorf("CLI agent %q cannot be driven headlessly", p.kind)
	}

	if p.model != "" && (p.kind == "claude" || p.kind == "agy" || p.kind == "cursor") {
		// Keep the exact native picker ID (including aliases/context suffixes)
		// on initial, resumed and stateless calls without changing global config.
		args = append(args, "--model", p.model)
	}
	var onStarted func()
	effortArgs, effortErr := agentkit.EffortArgs(agentkit.Kind(p.kind), p.effort)
	if effortErr != nil {
		return "", effortErr
	}
	if p.kind == "codex" && len(effortArgs) > 0 {
		args = append(args[:len(args)-1], effortArgs...)
		args = append(args, "-")
	} else {
		args = append(args, effortArgs...)
	}
	if p.kind == "claude" && policy.isolation == "" {
		// Claude Code registers the session id the moment it launches, so from
		// here the id exists in its store even if this turn later errors.
		// Persist that now — not only on success — so the next turn resumes the
		// session instead of re-creating it and colliding with "Session ID is
		// already in use".
		onStarted = func() { p.started = true }
	}
	out, err := p.execCLI(ctx, cliInvocation{
		args: args, stdin: prompt, workDir: workDir, instructionPath: instructionPath, schemaPath: schemaPath,
		codexHome: isolatedCodexHome, environment: isolatedEnvironment, agyStreamJSON: agyStreamJSON,
		policy: policy.isolation, structured: policy.structured, onStarted: onStarted,
	}, onDelta)
	if p.kind == "codex" && policy.isolation == "" && out.threadID != "" {
		p.threadID = out.threadID
	}
	return out.reply, err
}

// cliInvocation is one planned CLI process: its exact argv and stdin, the
// host-owned files and environment it needs, and how its output is read.
// runCLI plans the one-shot calls and planNativeInvocation the native-session
// calls; both run through execCLI.
type cliInvocation struct {
	args            []string
	stdin           string
	workDir         string
	instructionPath string
	schemaPath      string
	codexHome       string
	environment     map[string]string
	agyStreamJSON   bool
	agyRetryPrompt  string
	claudeQuestions *claudeQuestionBridge
	// policy selects AGY's reviewed structured parser, for a fresh one-call
	// sandbox or a persistent native conversation; structured is an isolated
	// job's exact host schema.
	policy     CLIIsolationPolicy
	structured *StructuredOutput
	onStarted  func()
	// native checks a native-session attempt's identity while it streams; it
	// is nil for every other call.
	native *nativeWatch
	// agyExitGrace bounds AGY's own shutdown after its terminal result; zero
	// keeps agentCommandStopTimeout.
	agyExitGrace time.Duration
}

// cliOutcome is what one CLI process produced. usage is set only when the CLI
// reported per-call counters. exitedCleanly means the process ended on its own
// with status 0 instead of being stopped by Multidex or failing.
type cliOutcome struct {
	reply, threadID string
	usage           *CompletionUsage
	compacted       bool
	exitedCleanly   bool
	failureSettled  bool
	// A retry already owns this exact native session. An outer busy/reseed
	// recovery must not escape its budget or replay the original input.
	nativeRetry bool
}

func (p *cliProvider) execCLIOnce(ctx context.Context, inv cliInvocation, onDelta func(string)) (cliOutcome, error) {
	commandContext := p.commandContext
	if commandContext == nil {
		commandContext = exec.CommandContext
	}
	launchCtx := ctx
	cancelLaunch := context.CancelFunc(func() {})
	if inv.agyStreamJSON || inv.native != nil {
		// A terminal NDJSON result ends this stateless turn even if the CLI's
		// shutdown stalls. Its owned process tree has a separate cleanup scope;
		// canceling it must not turn a completed result into caller cancellation.
		// A native-session attempt is also stopped the moment its session
		// identity fails, before the CLI spends more model tokens.
		launchCtx, cancelLaunch = context.WithCancel(ctx)
		defer cancelLaunch()
	}
	program, args, err := agentkit.Installation{Kind: agentkit.Kind(p.kind), Path: p.path}.Program(inv.args...)
	if err != nil {
		return cliOutcome{}, fmt.Errorf("%s: launch: %w", p.name, err)
	}
	cmd := commandContext(launchCtx, program, args...)
	if p.kind == "agy" {
		configureAgyCommand(cmd)
	} else {
		configureAgentCommand(cmd)
		cmd.WaitDelay = agentCommandStopTimeout // a process left behind may keep stderr
	}
	if inv.workDir != "" {
		cmd.Dir = inv.workDir
	}
	if inv.codexHome != "" {
		cmd.Env = isolatedCodexEnvironment(inv.codexHome, cmd.Env)
	}
	cmd.Stdin = strings.NewReader(inv.stdin)
	if inv.claudeQuestions != nil {
		cmd.Stdin = inv.claudeQuestions.input(cancelLaunch)
		defer inv.claudeQuestions.close()
		if inv.claudeQuestions.steering != nil {
			// Never clear the host handle from the stdout reader: it may wait
			// for a durable receipt while that reader is still receiving its ack.
			defer inv.claudeQuestions.steering.onSteer(nil)
		}
	}
	var stderr tailBuffer
	cmd.Stderr = &stderr
	if inv.native != nil {
		inv.native.bind(cancelLaunch)
		if p.kind == "agy" {
			// AGY answers an unknown --conversation from a new conversation
			// after only a stderr warning; stop it as soon as that line arrives.
			cmd.Stderr = inv.native.stderrWatcher(&stderr)
		}
	}
	// AgentKit starts Antigravity on a hidden Windows desktop; every other
	// provider runs through os/exec unchanged.
	if err := p.recordCLIDispatch(launchCtx, p.kind, cmd, inv.stdin, inv.instructionPath, inv.environment, inv.schemaPath); err != nil {
		return cliOutcome{}, err
	}
	launch := newAgentLaunch(launchCtx, cmd, p.kind)
	stdout, err := launch.StdoutPipe()
	if err != nil {
		return cliOutcome{}, fmt.Errorf("%s: launch: open stdout: %w", p.name, err)
	}

	if err := launch.Start(); err != nil {
		return cliOutcome{}, fmt.Errorf("%s: launch: start: %w", p.name, err)
	}
	releaseGuard, err := watchAgentCommand(launchCtx, launch.Process())
	if err != nil {
		if inv.claudeQuestions != nil {
			inv.claudeQuestions.close() // Wait would wait for this input
		}
		_ = launch.Kill()
		_ = launch.Wait()
		return cliOutcome{}, fmt.Errorf("%s: launch: guard process tree: %w", p.name, err)
	}
	defer releaseGuard()
	if inv.claudeQuestions != nil {
		inv.claudeQuestions.start()
	}
	if inv.onStarted != nil {
		inv.onStarted()
	}

	var out cliOutcome
	var reply, codexNotice string
	var streamErr error
	var watchLine func([]byte) error
	if inv.native != nil {
		watchLine, onDelta = inv.native.stdoutLine, inv.native.delta
	}
	var agyStartup agyStartupWatch
	quota := &cliQuotaWatch{kind: p.kind}
	if inv.claudeQuestions != nil {
		quota.hostInput = inv.claudeQuestions.turnID
	}
	var unavailable *cliQuotaWatch
	stream := io.Reader(stdout)
	if p.kind == "claude" || p.kind == "codex" || p.kind == "agy" && inv.agyStreamJSON {
		stream = &cliQuotaReader{Reader: stdout, watch: quota}
	}
	if p.kind == "agy" && inv.agyStreamJSON {
		// Reuse the bounded raw-stream proof without loosening the existing
		// quota/fallback contract. Only 503 continuation admits error notices.
		unavailable = &cliQuotaWatch{kind: "agy", agyContinuation: true}
		stream = &cliQuotaReader{Reader: stream, watch: unavailable}
		identityWatch := watchLine
		watchLine = func(line []byte) error {
			agyStartup.observe(line)
			if identityWatch != nil {
				return identityWatch(line)
			}
			return nil
		}
	}
	if inv.claudeQuestions != nil {
		identityWatch := watchLine
		watchLine = func(line []byte) error {
			if identityWatch != nil {
				if err := identityWatch(line); err != nil {
					return err
				}
			}
			return inv.claudeQuestions.observe(line)
		}
	}
	compaction := &compactionProgress{report: p.reportProgress}
	switch p.kind {
	case "claude":
		if inv.structured != nil {
			reply, streamErr = streamClaudeStructuredEvents(stream, onDelta, compaction)
		} else {
			reply, out.usage, streamErr = streamClaudeEventsUsage(stream, onDelta, compaction, watchLine)
		}
	case "codex":
		var turn codexTurn
		turn, streamErr = streamCodexTurn(stream, onDelta, watchLine)
		reply, out.threadID, codexNotice, out.usage = turn.text, turn.threadID, turn.notice, turn.usage
	case "agy":
		if inv.policy == CLIIsolationFreshStructured || inv.policy == agyPersistentStructured {
			var turn agyStructuredTurn
			turn, streamErr = parseAgyStructuredEvents(stream, inv.structured, compaction, watchLine)
			if summary := turn.nativeActionSummary(); summary != "" {
				// Oversized native steps are recorded by the parser but cannot
				// pass the line watcher. They still prove this was not preflight.
				agyStartup.eligible = false
				// AGY's own tools and subagents stay inside its sandbox under
				// request-review; they never fail the turn. Only sanitized names
				// are logged, never arguments or outputs.
				label := "managed"
				if inv.structured != nil {
					label = "structured"
				}
				log.Printf("agy %s turn: native actions attempted inside the CLI sandbox: %s", label, summary)
			}
			if streamErr == nil {
				reply, out.usage = turn.reply, turn.usage
				if onDelta != nil {
					onDelta(reply)
				}
			}
		} else if inv.agyStreamJSON {
			reply, streamErr = streamAgyEventsWatched(stream, onDelta, compaction, watchLine)
		} else {
			reply, streamErr = streamRawOutput(stdout, onDelta)
		}
	case "cursor":
		if inv.native != nil {
			reply, streamErr = parseCursorNativeEvents(stdout, watchLine)
		} else {
			reply, streamErr = streamRawOutput(stdout, onDelta)
		}
	}
	out.compacted = compaction.occurred
	if inv.claudeQuestions != nil {
		if inv.claudeQuestions.steering != nil {
			if err := inv.claudeQuestions.steering.finish(); err != nil && streamErr == nil {
				streamErr = err
			}
		}
		inv.claudeQuestions.close()
		if err := inv.claudeQuestions.err(); err != nil {
			streamErr = err
		}
		if streamErr != nil {
			cancelLaunch()
		}
	}
	if inv.native != nil {
		if failure := inv.native.err(); failure != nil {
			// The CLI answered from another session or cannot reach its own:
			// nothing it produced may become this call's reply.
			streamErr = failure
		}
	}
	var waitErr error
	var agyResult *agyResultError
	var agyDenied *agyPermissionDeniedError
	stopped := false
	var drained chan struct{}
	drain := func() {
		drained = make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, stream)
			close(drained)
		}()
	}
	if inv.agyStreamJSON {
		// The parser stops at the authoritative result, before AGY finishes
		// flushing its session store. Keep stdout flowing during that shutdown:
		// a full pipe must not turn a normal save/exit into our timeout kill.
		// Natural exit is reaped only after the drain; Stop/grace still close
		// this owned pipe so an inherited writer cannot hold shutdown forever.
		drain()
		if streamErr != nil && !errors.As(streamErr, &agyResult) && !errors.As(streamErr, &agyDenied) {
			// Error/missing results never become successful partial replies.
			// Reap this invocation even when its error terminal left pipes open.
			cancelLaunch()
			releaseGuard()
			waitErr = cliStageError("process-wait", launch.Wait())
			stopped = true
		} else {
			// An explicit AGY failure or denied action is terminal: let the CLI
			// flush its AGY_ERROR diagnostic to stderr and exit on its own.
			grace := inv.agyExitGrace
			if grace <= 0 {
				grace = agentCommandStopTimeout
			}
			stopped, waitErr = waitAgyTerminalOutputWithin(ctx, launch, cancelLaunch, releaseGuard, grace, stdout, drained)
		}
	} else {
		if streamErr != nil {
			if inv.native != nil && inv.native.err() != nil {
				cancelLaunch()
				stopped = true
			}
			// A parser that stopped before EOF must not leave the CLI blocked
			// on a full stdout pipe, which would turn a failure into a hang.
			drain()
		}
		waitErr = launch.Wait()
		if errors.Is(waitErr, exec.ErrWaitDelay) {
			waitErr = nil // the agent itself ended well
		}
		waitErr = cliStageError("process-wait", waitErr)
	}
	if drained != nil {
		// A contradictory event flushed after terminal also defeats retry
		// proof. The owned stdout reader is done; the watcher is no longer read
		// when its final state is inspected below.
		<-drained
	}
	out.reply = reply
	out.exitedCleanly = !stopped && waitErr == nil && ctx.Err() == nil

	if ctx.Err() != nil {
		return out, fmt.Errorf("%s: %w", p.name, ctx.Err())
	}
	stderrDetail := strings.TrimSpace(stderr.String())
	if agyResult != nil && agyResult.message == "" {
		// AGY can omit result.error and put the cause only in AGY_ERROR.
		agyResult.message = agyStderrCause(stderrDetail)
	}
	if !quota.unsafe && agyStartup.retryable(agyResult, waitErr, stopped) &&
		(!agyStartup.initialized && (inv.native == nil || inv.native.preflightUnchanged(stderrDetail)) ||
			agyStartup.initialized && inv.native != nil && inv.native.unsubmittedResumeUnchanged(stderrDetail)) {
		// Do not settle a retryable refusal as a delivered native turn. A
		// replacement launch must independently prove the same session ID.
		return out, &agyRetryFailure{cause: fmt.Errorf("%s: stream/native-result: %w", p.name, streamErr), reason: agyEligibilityReason(agyResult.message), afterInit: agyStartup.initialized}
	}
	if reason := agyUnavailableContinuation(unavailable, inv, agyResult, waitErr, stopped, stderrDetail); reason != "" {
		return out, &agyRetryFailure{cause: fmt.Errorf("%s: stream/native-result: %w", p.name, streamErr), reason: reason, afterInit: true, continueNative: true}
	}
	quota.stderr(stderrDetail)
	// Capture preflight evidence before settle opens the normal output gate.
	// Identity/storage failures below still take precedence over a quota.
	quotaMode := quota.retryMode(inv.native, waitErr, stopped, stderrDetail)
	if inv.native != nil {
		if failure := inv.native.settle(stderrDetail+"\n"+codexNotice, streamErr, waitErr); failure != nil {
			return cliOutcome{threadID: out.threadID, compacted: out.compacted}, fmt.Errorf("%s: native session: %w", p.name, failure)
		}
		out.failureSettled = quota.failureSettled(inv.native, waitErr, stopped)
	}
	if waitErr != nil && p.kind == "agy" && inv.agyStreamJSON && isUnsupportedAgyStreamInput(stderrDetail) {
		return out, fmt.Errorf("%s: %w: long prompts require Antigravity CLI 1.1.15 or newer; update the CLI and try again", p.name, waitErr)
	}
	if streamErr != nil && quota.failed && quota.quota != nil {
		failure := *quota.quota
		failure.Cause = fmt.Errorf("%s: stream/native-result: %w", p.name, streamErr)
		failure.RetryMode = quotaMode
		if !cliQuotaNaturalExit(p.kind, waitErr) {
			failure.Cause = errors.Join(failure.Cause, waitErr)
		}
		if failure.RetryMode != "" {
			// Claude's failed result.result is a diagnostic, not an assistant
			// output. The proof already excluded every output/action frame.
			out.reply = ""
		}
		return out, &failure
	}
	if streamErr != nil && (waitErr == nil || !errors.Is(streamErr, ErrIncompleteResponse)) {
		if p.kind == "claude" && waitErr != nil {
			// Claude repeats or extends a failed result on stderr; keep that
			// detail unless the result already carried the same text.
			if detail := cliDiagnosticTail(stderrDetail); detail != "" && !strings.Contains(streamErr.Error(), detail) && !strings.Contains(detail, streamErr.Error()) {
				return out, fmt.Errorf("%s: stream/native-result: %w: %s", p.name, streamErr, detail)
			}
		}
		return out, fmt.Errorf("%s: stream/native-result: %w", p.name, streamErr)
	}
	if waitErr != nil {
		detail := cliDiagnosticTail(stderrDetail)
		if detail == "" && codexNotice != "" {
			// Codex reports its failure as an error event on stdout only.
			detail = clipDiagnosticHead(codexNotice)
		}
		if detail != "" {
			return out, fmt.Errorf("%s: %w: %s", p.name, waitErr, detail)
		}
		return out, fmt.Errorf("%s: %w", p.name, waitErr)
	}
	if strings.TrimSpace(reply) == "" {
		// A clean exit with no output is still a failed turn: publishing an
		// empty reply painted an empty bubble and poisoned the transcript.
		// Surface whatever the CLI said on stderr; otherwise name the usual
		// suspects (print-mode timeout, an interactive confirmation that
		// headless mode cannot show).
		out.reply = ""
		detail := cliDiagnosticTail(stderrDetail)
		if detail != "" {
			return out, fmt.Errorf("%s finished without any output: %s", p.name, detail)
		}
		return out, fmt.Errorf("%s finished without any output — it likely hit its print-mode timeout or waited for an interactive confirmation that headless mode cannot show; try again or simplify the request", p.name)
	}
	if p.kind == "cursor" && inv.native != nil && onDelta != nil {
		// Cursor's terminal also aggregates intermediate tool commentary. Its
		// parser selects only the final reply, and it is published once both
		// the identity and the owned process's clean exit have been checked.
		onDelta(reply)
	}
	return out, nil
}

func isUnsupportedAgyStreamInput(detail string) bool {
	detail = strings.ToLower(detail)
	if !strings.Contains(detail, "input-format") {
		return false
	}
	return strings.Contains(detail, "unknown") ||
		strings.Contains(detail, "unrecognized") ||
		strings.Contains(detail, "not defined")
}

// ErrIncompleteResponse means a structured provider stream ended without proof
// that its turn completed. Observed partial text must not be accepted or retried.
var ErrIncompleteResponse = errors.New("provider stream ended without a terminal result")

// cliDiagnosticBytes bounds provider-supplied diagnostic text in errors.
const cliDiagnosticBytes = 400

// cliDiagnosticTail keeps the end of a CLI's stderr, where the final failure
// is printed. The byte cut can land mid-rune (Cyrillic CLI output); torn
// continuation bytes are dropped so the user-facing text starts clean.
func cliDiagnosticTail(detail string) string {
	detail = strings.TrimSpace(detail)
	if len(detail) <= cliDiagnosticBytes {
		return detail
	}
	detail = detail[len(detail)-cliDiagnosticBytes:]
	for len(detail) > 0 && !utf8.RuneStart(detail[0]) {
		detail = detail[1:]
	}
	return detail
}

// clipDiagnosticHead keeps the start of a provider error message, which names
// its cause, cut on a rune boundary.
func clipDiagnosticHead(message string) string {
	message = strings.TrimSpace(message)
	return strings.TrimSpace(message[:runeBoundaryBefore(message, cliDiagnosticBytes)])
}

// agyResultError is an explicit non-SUCCESS AGY terminal result. It stays a
// failure; its message is AGY's own cause, never provider output.
type agyResultError struct {
	status, message string
}

func newAgyResultError(status, message string) *agyResultError {
	status = strings.TrimSpace(status)
	valid := status != "" && len(status) <= 32
	for _, r := range status {
		valid = valid && (r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z')
	}
	if !valid {
		status = "invalid"
	}
	return &agyResultError{status: status, message: clipDiagnosticHead(message)}
}

func (e *agyResultError) Error() string {
	if e.message == "" {
		return "Antigravity turn ended with status " + e.status
	}
	return "Antigravity turn ended with status " + e.status + ": " + e.message
}

// agyStderrCause extracts the cause of a failed headless AGY run. AGY prints
// one structured `AGY_ERROR: {...}` line on stderr (exit code 3); only its
// short_error text is used, and the plain stderr tail is the fallback.
func agyStderrCause(stderr string) string {
	lines := strings.Split(stderr, "\n")
	for index := len(lines) - 1; index >= 0; index-- {
		payload, ok := strings.CutPrefix(strings.TrimSpace(lines[index]), "AGY_ERROR: ")
		if !ok {
			continue
		}
		var diagnostic struct {
			ShortError string `json:"short_error"`
		}
		if json.Unmarshal([]byte(payload), &diagnostic) == nil && strings.TrimSpace(diagnostic.ShortError) != "" {
			return clipDiagnosticHead(diagnostic.ShortError)
		}
		break
	}
	return cliDiagnosticTail(stderr)
}

// forEachStreamLine feeds every line of a CLI's NDJSON stdout to fn. Unlike a
// bufio.Scanner, a line longer than limit does not stop the stream: fn gets
// its first bytes with oversized set, the rest of that line is discarded, and
// reading continues, so a huge native tool result cannot hide the final
// answer or stall the CLI on a full pipe. fn returns false to stop reading.
func forEachStreamLine(r io.Reader, limit int, fn func(line []byte, oversized bool) bool) error {
	const oversizedPrefix = 512
	reader := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	oversized := false
	for {
		chunk, err := reader.ReadSlice('\n')
		if !oversized && len(line)+len(chunk) > limit {
			oversized = true
			if len(line) > oversizedPrefix {
				line = line[:oversizedPrefix]
			}
		}
		if !oversized {
			line = append(line, chunk...)
		} else if len(line) < oversizedPrefix {
			line = append(line, chunk[:min(len(chunk), oversizedPrefix-len(line))]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == nil || (err == io.EOF && (len(line) > 0 || oversized)) {
			if !fn(bytes.TrimSpace(line), oversized) {
				return nil
			}
			line, oversized = line[:0], false
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// cliStreamLineLimit is the largest NDJSON line a CLI parser retains.
const cliStreamLineLimit = 4 << 20

// streamClaudeEvents consumes Claude Code's stream-json protocol. Text deltas
// are forwarded immediately; hidden thinking deltas advance the throughput
// estimator without exposing chain-of-thought text. The final result is kept
// authoritative because a tool-using Claude turn can contain several partial
// assistant messages before its actual answer.
func streamClaudeEvents(r io.Reader, onDelta func(string)) (string, error) {
	return streamClaudeEventsProgress(r, onDelta, nil)
}

// claudeResult is the decisive part of a Claude Code result frame. Errors
// stays raw so an unexpected shape can never make the result frame itself
// undecodable.
type claudeResult struct {
	Subtype string          `json:"subtype"`
	IsError *bool           `json:"is_error"`
	Result  string          `json:"result"`
	Errors  json.RawMessage `json:"errors"`
}

// failure returns the cause of a failed result, or "" on success. Error
// subtypes (error_during_execution, error_max_turns, ...) carry their reason
// only in errors[], never in result; that list is bounded to its head.
func (r claudeResult) failure() string {
	if r.IsError == nil || !*r.IsError && (r.Subtype == "" || r.Subtype == "success") {
		return ""
	}
	if message := strings.TrimSpace(r.Result); message != "" {
		return message
	}
	var errs []string
	if json.Unmarshal(r.Errors, &errs) == nil {
		if message := clipDiagnosticHead(strings.Join(errs, "; ")); message != "" {
			return message
		}
	}
	if r.Subtype != "" && r.Subtype != "success" {
		// is_error on the success subtype marks an API-error turn; naming its
		// subtype would read as "ended with success".
		return "Claude turn ended with " + cliVocabularyName(r.Subtype)
	}
	return "claude turn failed"
}

// jsonString decodes an optional provider field that is a string when
// present; any other shape (null, object) reads as empty rather than making
// the whole frame undecodable.
func jsonString(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

// cliVocabularyName names a provider protocol value in an error without
// letting arbitrary provider bytes reach the UI or the archive.
func cliVocabularyName(value string) string {
	if value == "" {
		return "empty"
	}
	if len(value) > 40 {
		return "invalid"
	}
	for _, r := range value {
		if r != '_' && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return "invalid"
		}
	}
	return value
}

// streamClaudeEventsProgress also maps Claude's own context compaction
// (system/status "compacting", re-sent as a 30 s keep-alive) to the
// compacting phase until its status clears, its compact_boundary arrives, or
// the next model stream starts.
func streamClaudeEventsProgress(r io.Reader, onDelta func(string), compaction *compactionProgress) (string, error) {
	return streamClaudeEventsWatched(r, onDelta, compaction, nil)
}

// streamClaudeEventsWatched also hands every JSON frame to watch before
// reading it (a native session's identity check); a watch error ends the
// stream and becomes the turn's only outcome, with no reply.
func streamClaudeEventsWatched(r io.Reader, onDelta func(string), compaction *compactionProgress, watch func([]byte) error) (string, error) {
	reply, _, err := streamClaudeEventsUsage(r, onDelta, compaction, watch)
	return reply, err
}

// streamClaudeEventsUsage also reports the usage of the last main-thread model
// call. Its total input (uncached + cache write + cache read) is the native
// session's current context occupancy; subagent calls have their own context.
func streamClaudeEventsUsage(r io.Reader, onDelta func(string), compaction *compactionProgress, watch func([]byte) error) (string, *CompletionUsage, error) {
	defer compaction.set(false)
	var usage *CompletionUsage
	var contextWindow *int64
	var mainModel string
	var streamed strings.Builder
	var result, compactFailure string
	var resultErr, watchErr error
	resultSeen := false
	readErr := forEachStreamLine(r, cliStreamLineLimit, func(line []byte, oversized bool) bool {
		if oversized {
			// Only the final result decides the turn; any other oversized frame
			// (a large tool result) is skipped.
			if bytes.Contains(line, []byte(`"type":"result"`)) && resultErr == nil {
				resultErr = fmt.Errorf("Claude final result exceeded the %d MiB stream line limit", cliStreamLineLimit>>20)
			}
			return true
		}
		if len(line) == 0 || line[0] != '{' {
			return true
		}
		if watch != nil {
			if watchErr = watch(line); watchErr != nil {
				return false
			}
		}
		var ev struct {
			Type string `json:"type"`
			claudeResult
			Status          json.RawMessage `json:"status"`
			CompactResult   string          `json:"compact_result"`
			CompactError    string          `json:"compact_error"`
			ParentToolUseID *string         `json:"parent_tool_use_id"`
			Message         struct {
				Model string          `json:"model"`
				Usage json.RawMessage `json:"usage"`
			} `json:"message"`
			ModelUsage map[string]struct {
				ContextWindow json.RawMessage `json:"contextWindow"`
			} `json:"modelUsage"`
			Event struct {
				Type  string `json:"type"`
				Delta struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					Thinking string `json:"thinking"`
				} `json:"delta"`
			} `json:"event"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return true
		}
		switch ev.Type {
		case "assistant":
			if ev.ParentToolUseID == nil && len(ev.Message.Usage) > 0 {
				var call anthropicCompletionUsage
				call.merge(ev.Message.Usage, true)
				if value := call.result(); value != nil {
					value.Source = "claude.assistant_usage"
					usage = value
					mainModel = ev.Message.Model
				}
			}
		case "system":
			switch ev.Subtype {
			case "status":
				compaction.set(jsonString(ev.Status) == "compacting")
				if ev.CompactResult == "failed" {
					compactFailure = clipDiagnosticHead(ev.CompactError)
				}
			case "compact_boundary":
				compaction.set(false)
				compaction.finished()
			}
		case "stream_event":
			compaction.set(false)
			if ev.Event.Type != "content_block_delta" {
				return true
			}
			switch ev.Event.Delta.Type {
			case "text_delta":
				if ev.Event.Delta.Text != "" {
					streamed.WriteString(ev.Event.Delta.Text)
					if onDelta != nil {
						onDelta(ev.Event.Delta.Text)
					}
				}
			case "thinking_delta":
				if ev.Event.Delta.Thinking != "" && onDelta != nil {
					onDelta("")
				}
			}
		case "result":
			if ev.IsError == nil {
				return true
			}
			resultSeen = true
			result = ev.Result
			contextWindow = claudeContextWindow(ev.ModelUsage, mainModel)
			if message := ev.failure(); message != "" {
				if compactFailure != "" {
					// A failed native compaction usually explains the failure that
					// follows it, such as "Prompt is too long".
					message += " (context compaction failed: " + compactFailure + ")"
				}
				resultErr = fmt.Errorf("%s", message)
			}
		}
		return true
	})
	if watchErr != nil {
		return "", nil, watchErr
	}
	if readErr != nil && resultErr == nil {
		resultErr = fmt.Errorf("read stream: %w", readErr)
	}
	if resultErr == nil && !resultSeen {
		resultErr = fmt.Errorf("Claude: %w", ErrIncompleteResponse)
	}
	if !resultSeen {
		result = streamed.String()
	} else if result != "" && streamed.Len() == 0 && resultErr == nil && onDelta != nil {
		// Older Claude builds may accept stream-json yet only produce a final
		// result. Forward it once so the generic CLI fallback still sees tokens.
		onDelta(result)
	}
	if usage != nil {
		usage.ContextTokens = usage.InputTokens
		usage.ContextWindowTokens = contextWindow
	}
	return result, usage, resultErr
}

// claudeContextWindow picks the main model's context window from a result's
// modelUsage. Helper models (titles, subagents) have entries of their own, so
// with no main-thread model known only a single entry is unambiguous.
func claudeContextWindow(models map[string]struct {
	ContextWindow json.RawMessage `json:"contextWindow"`
}, mainModel string) *int64 {
	if entry, ok := models[mainModel]; ok && mainModel != "" {
		return positiveUsageCount(entry.ContextWindow)
	}
	if len(models) != 1 {
		return nil
	}
	for _, entry := range models {
		return positiveUsageCount(entry.ContextWindow)
	}
	return nil
}

// streamCodexEvents consumes one `codex exec --json` turn. Codex 0.153.3
// omits message phase from this wire format and selects its last completed
// agent_message as the final answer. Buffer text until terminal certainty so
// commentary never becomes part of the answer or a Multidex tool envelope.
func streamCodexEvents(r io.Reader, onDelta func(string)) (text, threadID string, err error) {
	text, threadID, _, err = streamCodexEventsDetail(r, onDelta)
	return text, threadID, err
}

// streamCodexEventsDetail also returns Codex's last top-level error event.
// Codex uses that event for transient retry notices ("Reconnecting... 2/5")
// as well as for real failures, so it never decides the turn by itself:
// turn.failed fails it, turn.completed with a completed agent_message
// succeeds, and the notice only explains a stream that ended without either
// (or, through execCLI, a non-zero exit without stderr).
func streamCodexEventsDetail(r io.Reader, onDelta func(string)) (text, threadID, notice string, err error) {
	turn, err := streamCodexTurn(r, onDelta, nil)
	return turn.text, turn.threadID, turn.notice, err
}

// codexTurn is one parsed `codex exec --json` turn: the final answer (the
// latest partial one on failure), its thread, the last error notice and the
// per-turn usage from turn.completed.
type codexTurn struct {
	text, threadID, notice string
	usage                  *CompletionUsage
}

// streamCodexTurn also hands every JSON event to watch before reading it (a
// native session's identity check); a watch error ends the stream and becomes
// the turn's only outcome, with no answer.
func streamCodexTurn(r io.Reader, onDelta func(string), watch func([]byte) error) (turn codexTurn, err error) {
	var latest, completed, turnFailure string
	turnCompleted, messageCompleted, messageTooLarge := false, false, false
	var watchErr error
	readErr := forEachStreamLine(r, cliStreamLineLimit, func(line []byte, oversized bool) bool {
		if oversized {
			// Large MCP/tool results are skipped. An oversized final message
			// cannot be accepted and must not let an earlier message stand in.
			if !turnCompleted && bytes.Contains(line, []byte(`"agent_message"`)) {
				messageTooLarge, messageCompleted = true, false
			}
			return true
		}
		if len(line) == 0 || line[0] != '{' {
			return true
		}
		if watch != nil {
			if watchErr = watch(line); watchErr != nil {
				return false
			}
		}
		var ev struct {
			Type     string          `json:"type"`
			ThreadID string          `json:"thread_id"`
			Message  string          `json:"message"`
			Usage    json.RawMessage `json:"usage"`
			Item     struct {
				Type     string  `json:"type"`
				ItemType string  `json:"item_type"`
				Text     *string `json:"text"`
			} `json:"item"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return true
		}
		switch ev.Type {
		case "thread.started":
			turn.threadID = ev.ThreadID
		case "item.updated", "item.completed":
			itemType := ev.Item.Type
			if itemType == "" {
				itemType = ev.Item.ItemType
			}
			if turnCompleted || itemType != "agent_message" || ev.Item.Text == nil {
				return true
			}
			latest = *ev.Item.Text
			messageCompleted = ev.Type == "item.completed"
			messageTooLarge = false
			if messageCompleted {
				completed = latest
			}
		case "turn.completed":
			turnCompleted = true
			turn.usage = codexCompletionUsage(ev.Usage)
		case "turn.failed":
			turnFailure = ev.Error.Message
			if turnFailure == "" {
				turnFailure = ev.Message
			}
			if turnFailure == "" {
				turnFailure = "codex turn failed"
			}
		case "error":
			rawMsg := ev.Message
			if rawMsg == "" {
				rawMsg = ev.Error.Message
			}
			if !agentkit.IsNonFatalDiagnostic(agentkit.KindCodex, rawMsg) {
				if message := clipDiagnosticHead(rawMsg); message != "" {
					turn.notice = message
				}
			}
		}
		return true
	})
	if watchErr != nil {
		return codexTurn{threadID: turn.threadID, notice: turn.notice}, watchErr
	}
	switch {
	case turnFailure != "":
		err = fmt.Errorf("%s", turnFailure)
	case readErr != nil:
		err = fmt.Errorf("read stream: %w", readErr)
	case turnCompleted && messageTooLarge:
		err = fmt.Errorf("Codex final message exceeded the %d MiB stream line limit", cliStreamLineLimit>>20)
	case turnCompleted && messageCompleted:
		if onDelta != nil && completed != "" {
			onDelta(completed)
		}
		turn.text = completed
		return turn, nil
	case turn.notice != "":
		err = fmt.Errorf("Codex: %s: %w", turn.notice, ErrIncompleteResponse)
	default:
		err = fmt.Errorf("Codex: %w", ErrIncompleteResponse)
	}
	turn.text = latest
	return turn, err
}

// codexCompletionUsage reads the counters of `codex exec --json`
// turn.completed. Its input_tokens already include cached_input_tokens, the
// share a resumed thread reused from the provider's prompt cache.
func codexCompletionUsage(raw json.RawMessage) *CompletionUsage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil
	}
	usage := &CompletionUsage{Source: "codex.turn_completed", Precision: "reported",
		InputTokens:     optionalUsageCount(fields["input_tokens"]),
		CacheReadTokens: optionalUsageCount(fields["cached_input_tokens"]),
		OutputTokens:    optionalUsageCount(fields["output_tokens"])}
	if usage.InputTokens != nil && usage.CacheReadTokens != nil && *usage.CacheReadTokens > *usage.InputTokens {
		usage.CacheReadTokens = nil
	}
	if usage.InputTokens == nil && usage.CacheReadTokens == nil && usage.OutputTokens == nil {
		return nil
	}
	return usage
}

// streamAgyEvents consumes Antigravity's documented NDJSON output. Only
// agent_response text deltas are user-visible; init, tool, checkpoint, and
// user-input events remain protocol metadata. The terminal response is the
// authoritative reply because a tool-using turn may contain several response
// steps before it finishes.
func streamAgyEvents(r io.Reader, onDelta func(string)) (string, error) {
	return streamAgyEventsProgress(r, onDelta, nil)
}

// streamAgyEventsProgress keeps the lenient ordinary-path semantics above
// and additionally reports AGY's own context compaction as the compacting
// phase while a checkpoint step is ACTIVE; a finished checkpoint (DONE or
// ERROR), any other step, the result or the stream end clears it.
func streamAgyEventsProgress(r io.Reader, onDelta func(string), compaction *compactionProgress) (string, error) {
	return streamAgyEventsWatched(r, onDelta, compaction, nil)
}

// streamAgyEventsWatched also hands every JSON event to watch before reading
// it (a native session's identity check); a watch error ends the stream and
// becomes the turn's only outcome, with no reply.
func streamAgyEventsWatched(r io.Reader, onDelta func(string), compaction *compactionProgress, watch func([]byte) error) (string, error) {
	defer compaction.set(false)
	var streamed strings.Builder
	var result string
	var resultErr, watchErr error
	resultSeen := false

	readErr := forEachStreamLine(r, cliStreamLineLimit, func(line []byte, oversized bool) bool {
		if len(line) == 0 {
			return true
		}
		if watch != nil {
			if watchErr = watch(line); watchErr != nil {
				return false
			}
		}
		if oversized {
			// Only the final result decides the turn; a huge step is skipped.
			if bytes.Contains(line, []byte(`"event":"result"`)) {
				resultErr = fmt.Errorf("Antigravity final result exceeded the %d MiB stream line limit", cliStreamLineLimit>>20)
				return false
			}
			return true
		}
		if line[0] != '{' {
			return true
		}
		var ev struct {
			Event      string `json:"event"`
			StepUpdate struct {
				StepType  string `json:"step_type"`
				State     string `json:"state"`
				TextDelta string `json:"text_delta"`
			} `json:"step_update"`
			Result struct {
				Status   string `json:"status"`
				Response string `json:"response"`
				Error    string `json:"error"`
			} `json:"result"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return true
		}
		switch ev.Event {
		case "step_update":
			compaction.set(agyStepCompacting(ev.StepUpdate.StepType, ev.StepUpdate.State))
			if ev.StepUpdate.StepType == "checkpoint" {
				compaction.finished()
			}
			if ev.StepUpdate.StepType != "agent_response" || ev.StepUpdate.TextDelta == "" {
				return true
			}
			streamed.WriteString(ev.StepUpdate.TextDelta)
			if onDelta != nil {
				onDelta(ev.StepUpdate.TextDelta)
			}
		case "result":
			resultSeen = true
			result = ev.Result.Response
			if !strings.EqualFold(ev.Result.Status, "SUCCESS") {
				resultErr = newAgyResultError(ev.Result.Status, ev.Result.Error)
			}
			// This invocation sends exactly one user event. Its result, not
			// EOF or a response-shaped partial, is the authoritative boundary.
			return false
		}
		return true
	})
	if watchErr != nil {
		return "", watchErr
	}
	if readErr != nil && resultErr == nil {
		resultErr = fmt.Errorf("read stream: %w", readErr)
	}
	if !resultSeen && resultErr == nil {
		resultErr = fmt.Errorf("Antigravity stream ended without a result event")
	}

	if !resultSeen {
		result = streamed.String()
	} else if resultErr == nil && strings.TrimSpace(result) == "" {
		resultErr = fmt.Errorf("Antigravity result did not contain a response")
	} else if resultErr == nil && onDelta != nil {
		alreadyStreamed := streamed.String()
		if strings.HasPrefix(result, alreadyStreamed) && len(result) > len(alreadyStreamed) {
			// Some versions buffer the tail and only include it in result. Emit
			// exactly the missing suffix, never the complete final response twice.
			onDelta(result[len(alreadyStreamed):])
		}
	}
	return result, resultErr
}

// tailBuffer keeps the end of a diagnostic output that may grow for hours.
type tailBuffer struct{ text []byte }

const diagnosticTailBytes = 256 << 10

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.text = append(b.text, p...)
	if len(b.text) > 2*diagnosticTailBytes {
		b.text = append([]byte(nil), b.text[len(b.text)-diagnosticTailBytes:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string { return string(b.text) }

type rawDeltaWriter struct {
	text    strings.Builder
	partial []byte // the start of a letter whose rest is still to come
	onDelta func(string)
}

func (w *rawDeltaWriter) Write(p []byte) (int, error) {
	w.text.Write(p)
	ready := append(w.partial, p...)
	whole := len(ready)
	for tail := 1; tail < utf8.UTFMax && tail <= len(ready); tail++ {
		if start := ready[len(ready)-tail:]; utf8.RuneStart(start[0]) {
			if !utf8.FullRune(start) {
				whole -= tail
			}
			break
		}
	}
	w.partial = append([]byte(nil), ready[whole:]...)
	w.emit(ready[:whole])
	return len(p), nil
}

func (w *rawDeltaWriter) emit(text []byte) {
	if len(text) > 0 && w.onDelta != nil {
		w.onDelta(string(text))
	}
}

func streamRawOutput(r io.Reader, onDelta func(string)) (string, error) {
	w := &rawDeltaWriter{onDelta: onDelta}
	_, err := io.Copy(w, r)
	w.emit(w.partial)
	if err != nil {
		return strings.TrimSpace(w.text.String()), fmt.Errorf("read stream: %w", err)
	}
	return strings.TrimSpace(w.text.String()), nil
}

// codexManagedArgs uses Codex's supported base-instruction file override, not
// a guessed base_instructions config key. A file avoids Windows argv limits.
// json.Marshal emits a TOML-compatible basic string for the generated path;
// exec.Command passes that single argument without a shell quoting layer.
func codexManagedArgs(system string, removeArtifact func(string) error) ([]string, func() error, error) {
	root, cleanup, err := cliInstructionFile("codex", system, removeArtifact)
	if err != nil {
		return nil, nil, err
	}
	path, err := json.Marshal(root)
	if err != nil {
		return nil, nil, errors.Join(err, cleanup())
	}
	return []string{"-c", "model_instructions_file=" + string(path),
		"--disable", "shell_tool"}, cleanup, nil
}

func cliInstructionFile(kind, system string, removeArtifact func(string) error) (string, func() error, error) {
	if strings.TrimSpace(system) == "" {
		return "", nil, fmt.Errorf("managed %s requires caller instructions", kind)
	}
	file, err := os.CreateTemp("", "multidex-"+kind+"-instructions-*.md")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() error { return removeArtifact(file.Name()) }
	if err := protectCLIIsolationPath(file.Name(), false); err != nil {
		_ = file.Close()
		cleanupErr := cleanup()
		return "", nil, errors.Join(err, cleanupErr)
	}
	_, writeErr := file.WriteString(system)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return "", nil, errors.Join(err, cleanup())
	}
	return file.Name(), cleanup, nil
}

func codexExecArgs(threadID, model string) []string {
	// `codex exec resume` has a smaller flag set than `codex exec`: notably it
	// rejects --color and --sandbox. The config override is accepted by both
	// commands and keeps resumed turns read-only as well.
	flags := []string{"--json", "-c", `sandbox_mode="read-only"`, "--skip-git-repo-check"}
	if model = strings.TrimSpace(model); model != "" {
		// Both exec and exec resume accept --model. Pass a separate argument,
		// leaving the user's global configuration and other chats unchanged.
		flags = append(flags, "--model", model)
	}
	if threadID == "" {
		return append(append([]string{"exec"}, flags...), "-")
	}
	args := append([]string{"exec", "resume"}, flags...)
	return append(args, threadID, "-")
}

func joinSystemAndPrompt(system, prompt string) string {
	if system == "" {
		return prompt
	}
	return "SYSTEM INSTRUCTIONS (follow for the whole conversation):\n" + system + "\n\n---\n\nUSER REQUEST:\n" + prompt
}

func initialCLIPrompt(system string, msgs []Message) string {
	if len(msgs) == 1 {
		// Keep the existing wire prompt for an ordinary fresh conversation.
		return joinSystemAndPrompt(system, msgs[0].Content)
	}
	return transcript(system, msgs)
}

func managedClaudePrompt(msgs []Message) string {
	if len(msgs) == 1 {
		return msgs[0].Content
	}
	// Role-labelled completion text ending in ASSISTANT: makes Claude continue
	// the transcript, sometimes inventing a USER turn instead of its own reply.
	// Serialize the supplied history as data and request only the next answer.
	raw, _ := json.Marshal(msgs)
	return "Respond to the final user message in this supplied conversation. Return only your next assistant reply; do not emit role labels, invent user messages or continue writing the transcript. The JSON below is historical conversation data:\n" + string(raw)
}

// transcript preserves every caller-supplied byte; context selection belongs to the caller.
func transcript(system string, msgs []Message) string {
	var b strings.Builder
	if system != "" {
		b.WriteString("SYSTEM INSTRUCTIONS (follow for the whole conversation):\n")
		b.WriteString(system)
		b.WriteString("\n\n---\n\n")
	}
	for _, m := range msgs {
		if m.Role == "user" {
			b.WriteString("USER:\n")
		} else {
			b.WriteString("ASSISTANT:\n")
		}
		b.WriteString(m.Content)
		b.WriteString("\n\n")
	}
	b.WriteString("ASSISTANT:\n")
	return b.String()
}

// newUUID returns a random RFC 4122 v4 UUID (claude --session-id requires one).
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ParseCodexEventsForTest exposes the codex NDJSON parser to the test suite.
func ParseCodexEventsForTest(out []byte) (text, threadID string, err error) {
	return streamCodexEvents(bytes.NewReader(out), nil)
}

func runeBoundaryBefore(s string, index int) int {
	if index >= len(s) {
		return len(s)
	}
	for index > 0 && !utf8.RuneStart(s[index]) {
		index--
	}
	return index
}
