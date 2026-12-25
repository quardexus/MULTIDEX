// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/quardexus/agentkit"
)

// Native CLI sessions let a public conversation continue the CLI agent's own
// session, so a call appends only its new input instead of resending the whole
// transcript. AgentKit knows each CLI's addressing flags, where it reports its
// id and what a failed resume looks like. The host owns the binding: which id,
// create or resume, and the exact delta. Inference owns the launch: argv, the
// stable workspace, the identity checks while the CLI streams and the single
// in-call reseed when the recorded session cannot continue. Multidex never
// selects a session by recency or through a picker, never forks one and never
// deletes one; every id it passes comes from the host and is a canonical UUID.

const (
	// NativeActionCreate bootstraps a new native session from Request.Messages.
	NativeActionCreate = "create"
	// NativeActionResume appends NativeSessionRequest.Delta to a recorded session.
	NativeActionResume = "resume"
)

// NativeSessionRequest binds one call of a public conversation to the native
// session of a supported CLI, or an explicitly imported GUI conversation.
// Internal one-call jobs (workers, memory, context optimization) never set it
// and stay isolated.
type NativeSessionRequest struct {
	// Action is NativeActionCreate or NativeActionResume.
	Action string
	// ID is the session to resume. On create it is Claude's id preallocated by
	// the host, or empty to let inference preallocate one and report it through
	// OnID. Other supported CLIs assign their own id, so a create leaves it empty.
	ID string
	// WorkDir is the host's stable native workspace, or an imported session's
	// original workspace. It must be absolute. Only host-created workspaces
	// are created and protected here; an imported workspace is only inspected.
	WorkDir string
	// Delta is exactly the input a resume appends, in order.
	Delta []Message
	// BootstrapMessages is an optional host-projected Codex bootstrap. It is
	// used only for create/reseed, while Request.Messages remains the logical
	// history. It never replaces a healthy resume delta or a pinned quota
	// RetryBootstrap packet. Other native providers ignore it.
	BootstrapMessages []Message
	// RetryBootstrap is host-only proof that a created, confirmed session did
	// not accept its first input. Address that exact ID with resume, but resend
	// its bootstrap body (including AGY's embedded root) instead of a delta.
	RetryBootstrap bool
	// RequireResume forbids replacing an imported session or a quota
	// continuation with a new one. Only the confirmed native ID owns its history.
	RequireResume bool
	// Imported keeps the native conversation's original root instructions and
	// workspace. Artifacts belong to the host, never to that external project.
	Imported    bool
	ImportID    string
	ProfileID   string
	ArtifactDir string
	// Label names a new Claude session in the user's session list.
	Label string
	// OnID durably records an id the host did not supply: a new CLI-assigned id
	// or a reseed's new id. It runs as soon as the id is known (for Claude before
	// launch), on the calling goroutine; an error stops the call.
	OnID func(id string) error
	// OnSteer installs a handle only while the native transport has a confirmed
	// active turn. It is called with nil before the attempt returns, outside
	// the RPC reader, and may wait for the host's durable steering receipt.
	// Unsupported transports never install a handle. Nil preserves CLI exec.
	OnSteer func(NativeSteerer)
	// OnQuestion waits for the host's durable answer to a native clarification.
	// Its context ends when the native request resolves or the call stops.
	// Tool permission requests are never forwarded through this callback.
	OnQuestion func(context.Context, NativeQuestionRequest) (NativeQuestionResponse, error)

	lockTools bool // Request.LockNativeTools
}

// NativeSessionResult reports the native session a call ran in.
type NativeSessionResult struct {
	// InputNotSent is positive adapter proof that dispatch of this call's input
	// never started. It is not inferred from a transient-looking error string.
	InputNotSent bool `json:"input_not_sent,omitempty"`
	// ID is the session of the final attempt. It is empty only when a new
	// CLI-assigned session ended without reporting a usable id.
	ID string `json:"id,omitempty"`
	// Action is the final attempt's action: NativeActionCreate after a reseed.
	Action string `json:"action"`
	// Reseeded reports that the requested session could not continue and a new
	// one was bootstrapped from Request.Messages within this call. ReseedReason
	// is AgentKit's stable reason token (id_mismatch, not_found, ...), or
	// id_missing when a resumed Antigravity turn reported no conversation id.
	Reseeded     bool   `json:"reseeded,omitempty"`
	ReseedReason string `json:"reseed_reason,omitempty"`
	// Compacted reports that the CLI compacted its own context during the call.
	Compacted bool `json:"compacted,omitempty"`
	// ExitedCleanly reports that the CLI process ended on its own with status 0.
	// A resident runtime instead reports RuntimeReusable after a confirmed turn.
	ExitedCleanly bool `json:"exited_cleanly"`
	// RuntimeReusable proves a successful terminal from a healthy retained
	// runtime. It never implies process exit or authorizes replay of input.
	RuntimeReusable bool `json:"runtime_reusable,omitempty"`
	// FailureSettled proves an authoritative failed terminal in the confirmed
	// session, followed by its natural process exit, without observed native
	// actions/output. It does not make replay of external side effects safe and
	// must not make the failed native session reusable.
	FailureSettled bool `json:"failure_settled,omitempty"`
}

// agyPersistentStructured is FreshStructured's counterpart for a native AGY
// conversation: the same --sandbox, --disable-slash-commands, request-review
// check and response envelope, but run in the host's stable native workspace
// with the schema kept outside it and per-call attachment copies inside it,
// so --conversation can continue the session without broader file grants.
// It is internal; only Request.Native selects it.
const agyPersistentStructured CLIIsolationPolicy = "persistent-structured-sandbox"

// agyNativeResumeHeader opens every resumed AGY message. It is fixed host text
// that never starts with "/" or "@", so AGY cannot take it for a slash command
// or a file mention, and it points back to the instructions of the bootstrap.
const agyNativeResumeHeader = "Multidex continuation of this conversation. The next message follows under the same Multidex instructions given at the start of this conversation."

// nativeBusyRetryDelay lets a process abandoned by a canceled turn release the
// session before the single retry of a busy resume.
const nativeBusyRetryDelay = 400 * time.Millisecond

// nativeLabelBytes bounds a Claude session's display name.
const nativeLabelBytes = 120

// validateNativeSession fails closed before resolution: a native session is
// only for a public conversation on a supported CLI, never for an isolated or
// structured internal job, and every id that reaches argv must be a canonical UUID.
func validateNativeSession(request Request) error {
	native := request.Native
	switch {
	case request.CLIIsolation != "":
		return fmt.Errorf("native CLI sessions cannot run under CLI isolation policy %q", request.CLIIsolation)
	case request.StructuredOutput != nil:
		return fmt.Errorf("native CLI sessions do not support structured output")
	case native.RetryBootstrap && native.Action != NativeActionResume:
		return fmt.Errorf("native retry bootstrap requires an exact resume")
	case native.RequireResume && native.Action != NativeActionResume:
		return fmt.Errorf("native required resume cannot create a session")
	}
	rawID := strings.TrimPrefix(request.Provider, "cli:")
	acpRoute := isKnownACPAgent(rawID)
	switch request.Provider {
	case "cli:claude", "cli:codex", "cli:agy", "cli:cursor":
	default:
		if !acpRoute {
			return fmt.Errorf("native CLI sessions are unsupported for provider %q", request.Provider)
		}
	}
	if acpRoute {
		if native.Action == NativeActionResume && strings.TrimSpace(native.ID) == "" {
			return fmt.Errorf("native session id is required")
		}
		if native.Action != NativeActionCreate && native.Action != NativeActionResume {
			return fmt.Errorf("native session action %q is unsupported", cliVocabularyName(native.Action))
		}
		if native.WorkDir == "" || !filepath.IsAbs(native.WorkDir) {
			return fmt.Errorf("a native session needs an absolute workspace")
		}
		if len(request.Messages) == 0 {
			return fmt.Errorf("no message to send")
		}
		return nil
	}
	kind := agentkit.CanonicalNativeKind(agentkit.Kind(strings.TrimPrefix(request.Provider, "cli:")))
	if native.Imported && (!native.RequireResume || native.Action != NativeActionResume || native.RetryBootstrap || native.ProfileID == "" || native.ImportID == "" || !filepath.IsAbs(native.ArtifactDir)) {
		return fmt.Errorf("imported native session requires its original profile, import identity and private artifact directory")
	}
	switch native.Action {
	case NativeActionCreate:
		if len(native.Delta) != 0 {
			return fmt.Errorf("a native session create takes its input from Messages, not Delta")
		}
		if native.ID != "" {
			if kind != agentkit.KindClaude {
				return fmt.Errorf("%s assigns its own native session id", request.Provider)
			}
			if err := agentkit.ValidateNativeID(kind, native.ID); err != nil {
				return fmt.Errorf("native session id: %w", err)
			}
		}
	case NativeActionResume:
		if err := agentkit.ValidateNativeID(kind, native.ID); err != nil {
			return fmt.Errorf("native session id: %w", err)
		}
		present := false
		for _, message := range native.Delta {
			present = present || strings.TrimSpace(message.Content) != ""
		}
		if !present {
			return fmt.Errorf("a native session resume needs a nonempty delta")
		}
	default:
		return fmt.Errorf("native session action %q is unsupported", cliVocabularyName(native.Action))
	}
	if native.WorkDir == "" || !filepath.IsAbs(native.WorkDir) {
		return fmt.Errorf("a native session needs an absolute workspace")
	}
	if len(request.Messages) == 0 {
		return fmt.Errorf("no message to send")
	}
	return nil
}

// streamNative runs one Request.Native call: the requested create or resume,
// at most one retry of a resume whose session another process still holds,
// and at most one reseed. A reseed bootstraps a new session from msgs when the
// recorded one cannot continue (unknown, unreadable, or the CLI answered from
// another session) and nothing of the failed attempt has reached the caller.
// Any other failure, and a failed reseed, ends the call.
func (p *cliProvider) streamNative(ctx context.Context, system string, msgs []Message, onDelta func(string), native NativeSessionRequest, managed bool) (CompletionResult, *NativeSessionResult, error) {
	if len(msgs) == 0 {
		return CompletionResult{}, nil, fmt.Errorf("no message to send")
	}
	if p.protocol == agentkit.ProtocolACP {
		return p.streamACPNative(ctx, system, msgs, onDelta, native, managed)
	}
	if p.kind != "agy" {
		msgs = mergeConsecutiveRoles(msgs)
	}
	if native.Imported {
		if err := p.verifyImportedNativeProfile(ctx, native); err != nil {
			return CompletionResult{}, &NativeSessionResult{ID: native.ID, Action: native.Action, InputNotSent: true}, err
		}
	}
	if err := prepareNativeRequestWorkspace(native); err != nil {
		return CompletionResult{}, &NativeSessionResult{ID: native.ID, Action: native.Action, InputNotSent: true}, fmt.Errorf("%s: launch: prepare native workspace: %w", p.name, err)
	}
	action, id := native.Action, native.ID
	if action == NativeActionCreate && id == "" {
		var err error
		if id, err = p.preallocateNativeID(native.OnID); err != nil {
			return CompletionResult{}, nil, err
		}
	}
	result := &NativeSessionResult{}
	busyRetried := false
	for {
		attempt, err := p.runNativeAttempt(ctx, system, msgs, onDelta, native, managed, action, id)
		result.Action, result.ID = action, attempt.id
		result.Compacted, result.ExitedCleanly = attempt.compacted, attempt.exitedCleanly
		result.RuntimeReusable = attempt.runtimeReusable
		result.FailureSettled = attempt.failureSettled
		result.InputNotSent = attempt.inputNotSent
		if err == nil {
			return CompletionResult{Text: attempt.reply, Usage: attempt.usage}, result, nil
		}
		if ctx.Err() != nil || attempt.forwarded || attempt.nativeRetry {
			return CompletionResult{Text: attempt.reply}, result, err
		}
		busy := errors.Is(err, agentkit.ErrNativeSessionBusy)
		switch {
		case busy && action == NativeActionResume && !busyRetried:
			busyRetried = true
			select {
			case <-ctx.Done():
				return CompletionResult{}, result, err
			case <-time.After(nativeBusyRetryDelay):
			}
			continue
		case !native.RequireResume && !result.Reseeded && (errors.Is(err, agentkit.ErrNativeSessionUnavailable) || busy && action == NativeActionCreate):
			// A create that collides with an existing id cannot know what that
			// session holds, so it moves to a new id as well.
			result.Reseeded, result.ReseedReason = true, nativeFailureReason(err)
			action = NativeActionCreate
			if id, err = p.preallocateNativeID(native.OnID); err != nil {
				return CompletionResult{}, result, err
			}
			continue
		}
		return CompletionResult{Text: attempt.reply}, result, err
	}
}

// preallocateNativeID picks a new Claude session id and has the host record it
// before launch. The other supported CLIs report their own id while they run, so
// for them it returns "".
func (p *cliProvider) preallocateNativeID(onID func(string) error) (string, error) {
	id, ok := agentkit.NewNativeSessionID(agentkit.Kind(p.kind))
	if !ok {
		return "", nil
	}
	if onID != nil {
		if err := onID(id); err != nil {
			return "", fmt.Errorf("%s: record native session id: %w", p.name, err)
		}
	}
	return id, nil
}

// nativeAttempt is one native CLI process of a call.
type nativeAttempt struct {
	inputNotSent    bool
	reply           string
	usage           *CompletionUsage
	id              string
	compacted       bool
	exitedCleanly   bool
	runtimeReusable bool
	failureSettled  bool
	nativeRetry     bool
	// forwarded reports that visible output of this attempt already reached
	// the caller, so a reseed could no longer replace it.
	forwarded bool
}

func (p *cliProvider) runNativeAttempt(ctx context.Context, system string, msgs []Message, onDelta func(string), native NativeSessionRequest, managed bool, action, id string) (attempt nativeAttempt, resultErr error) {
	if p.kind == "codex" && native.lockTools {
		if err := p.settleCodexRuntime(ctx, id); err != nil {
			return nativeAttempt{id: id, inputNotSent: true}, fmt.Errorf("%s: launch: end the previous session process: %w", p.name, err)
		}
	} else if p.kind == "codex" && (native.OnSteer != nil || native.OnQuestion != nil) {
		return p.runCodexAppAttempt(ctx, system, msgs, onDelta, native, managed, action, id)
	}
	removeArtifact := removeCLIIsolationArtifact
	if p.removeIsolationArtifact != nil {
		removeArtifact = p.removeIsolationArtifact
	}
	inv, cleanup, err := p.planNativeInvocation(ctx, system, msgs, native, managed, action, id, removeArtifact)
	if err != nil {
		return nativeAttempt{id: id, inputNotSent: true}, err
	}
	defer func() {
		if err := cleanup(); err != nil {
			attempt.failureSettled = false
			resultErr = errors.Join(resultErr, err)
		}
	}() // after the process has exited, including launch and cancel failures
	watch := newNativeWatch(agentkit.Kind(p.kind), action == NativeActionResume, id, native.OnID, onDelta)
	watch.requireID = native.RequireResume
	inv.native = watch
	out, err := p.execCLI(ctx, inv, onDelta)
	if native.RequireResume && !watch.confirmed {
		out.reply = ""
	}
	return nativeAttempt{reply: out.reply, usage: out.usage, id: watch.boundID(), compacted: out.compacted,
		exitedCleanly: out.exitedCleanly, failureSettled: out.failureSettled, nativeRetry: out.nativeRetry, forwarded: watch.forwarded}, err
}

// planNativeInvocation builds one native attempt: AgentKit's argv for the
// create or resume, the stdin (the whole bootstrap from msgs, or exactly the
// rendered delta on resume) and the stable workspace as cwd. The same policy
// flags go with both forms, so a resume keeps the session's sandbox, tools and
// instructions. The cleanup removes the per-call instruction file once the
// process has exited.
func (p *cliProvider) planNativeInvocation(ctx context.Context, system string, msgs []Message, native NativeSessionRequest, managed bool, action, id string, removeArtifact func(string) error) (_ cliInvocation, _ func() error, err error) {
	resume := action == NativeActionResume
	appendDelta := resume && !native.RetryBootstrap
	cleanup := func() error { return nil }
	inv := cliInvocation{workDir: native.WorkDir}
	var flags []string
	switch p.kind {
	case "cursor":
		// Preserve Cursor's existing print-mode permission policy. Only the
		// machine output and explicit session address change; no force, trust,
		// native tools or permission grants are added for a resume.
		flags = []string{"-p", "--output-format", "stream-json"}
		if appendDelta {
			inv.stdin = nativeDeltaText(native.Delta)
		} else {
			inv.stdin = transcript(system, msgs)
		}
	case "claude":
		if flags, inv.instructionPath, cleanup, err = p.claudeNativeFlags(system, native, managed, removeArtifact); err != nil {
			return cliInvocation{}, nil, err
		}
		switch {
		case appendDelta:
			inv.stdin = nativeDeltaText(native.Delta)
		case managed:
			inv.stdin = managedClaudePrompt(msgs)
		default:
			inv.stdin = initialCLIPrompt(system, msgs)
		}
		if !resume {
			flags = append(flags, "-n", nativeSessionLabel(native.Label))
		}
	case "codex":
		// Read-only as every Codex call. The workspace is the process cwd,
		// since `codex exec resume` refuses -C.
		inv.stdin = codexNativeInput(system, msgs, native, managed && !native.Imported, action)
		if err := validateCodexIntake(inv.stdin); err != nil {
			return cliInvocation{}, nil, err
		}
		flags = []string{"--json", "-c", `sandbox_mode="read-only"`, "--skip-git-repo-check"}
		if managed && native.Imported {
			flags = append(flags, "--disable", "shell_tool")
		} else if managed {
			overrides, removeRoot, err := codexManagedArgs(system, removeArtifact)
			if err != nil {
				return cliInvocation{}, nil, fmt.Errorf("%s: launch: prepare instructions: %w", p.name, err)
			}
			cleanup = func() error {
				if err := removeRoot(); err != nil {
					return fmt.Errorf("%s: cleanup Codex instruction file: %w", p.name, err)
				}
				return nil
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(overrides[1], "model_instructions_file=")), &inv.instructionPath); err != nil {
				return cliInvocation{}, nil, errors.Join(&dispatchRecordError{err}, cleanup())
			}
			flags = append(flags, overrides...)
		}
		if native.lockTools {
			flags = append(append(flags, codexUserConfigOff...), codexLockOverrides()...)
		}
	case "agy":
		var content string
		header := agyNativeResumeHeader
		artifactDir := native.WorkDir
		if native.Imported {
			header = "Multidex continuation of this existing conversation. Apply the current integration instructions supplied with new input while retaining the existing conversation."
			artifactDir = native.ArtifactDir
		}
		inv.agyRetryPrompt = header + "\n\nUSER:\n" + agyUnavailableContinueNote
		if managed {
			// The refusal names the CLI itself.
			if err := agyManagedVersionError(p.managedAgyVersion(ctx)); err != nil {
				return cliInvocation{}, nil, err
			}
			schemaPath, err := prepareAgyNativeSchema(artifactDir)
			if err != nil {
				return cliInvocation{}, nil, fmt.Errorf("%s: create response schema: %w", p.name, err)
			}
			inv.policy, inv.schemaPath = agyPersistentStructured, schemaPath
			flags = agyStructuredFlags(schemaPath)
			inputs, err := prepareAgyAttachmentInputs(ctx, artifactDir, msgs, native.Delta, removeArtifact)
			if err != nil {
				return cliInvocation{}, nil, fmt.Errorf("%s: launch: prepare file inputs: %w", p.name, err)
			}
			msgs, native.Delta, cleanup = inputs.messages, inputs.delta, inputs.cleanup
			attachments := len(messageAttachments(msgs)) != 0 || len(messageAttachments(native.Delta)) != 0
			inv.agyRetryPrompt = header + "\n\n" + agyNativeEnvelopeFor(attachments) + "\n\n" + inputs.manifest + "USER:\n" + agyUnavailableContinueNote
			if appendDelta {
				reminder := agyNativeEnvelopeFor(attachments)
				content = header + "\n\n" + reminder + "\n\n" + inputs.manifest + "USER:\n" + nativeDeltaText(native.Delta)
			} else {
				content = agyStructuredPreambleFor(attachments) + agyResponseInstructions + inputs.manifest + transcript(system, msgs)
			}
		} else {
			// Ordinary chat keeps its established policy: native tools approved
			// inside AGY's sandbox. Only stream-json reports the conversation id.
			flags = []string{"--sandbox", "--dangerously-skip-permissions", "--disable-slash-commands", "--print-timeout", "24h",
				"--input-format", "stream-json", "--output-format", "stream-json"}
			if appendDelta {
				content = header + "\n\nUSER:\n" + nativeDeltaText(native.Delta)
			} else {
				content = transcript(system, msgs)
			}
		}
		// The cap is AGY's per-message intake, so it applies to exactly the
		// bytes this call sends: the bootstrap, or on resume only the delta.
		if err := validateAntigravityIntake(content); err != nil {
			return cliInvocation{}, nil, errors.Join(fmt.Errorf("%s: %w", p.name, err), cleanup())
		}
		if inv.stdin, err = agyStreamInput(content); err != nil {
			return cliInvocation{}, nil, errors.Join(fmt.Errorf("%s: encode stream input: %w", p.name, err), cleanup())
		}
		inv.agyStreamJSON, inv.agyExitGrace = true, agyNativeExitGrace
	default:
		return cliInvocation{}, nil, fmt.Errorf("CLI agent %q has no native sessions", p.kind)
	}
	turn := agentkit.TurnArgvOptions{Kind: agentkit.Kind(p.kind), Model: p.model, Effort: p.effort, Flags: flags}
	if resume {
		turn.ResumeID = id
	} else {
		turn.NewID = id
	}
	if inv.args, err = agentkit.TurnArgv(turn); err != nil {
		return cliInvocation{}, nil, errors.Join(fmt.Errorf("%s: launch: %w", p.name, err), cleanup())
	}
	if p.kind == "claude" {
		// Full history keeps grants for earlier files after a resume. Include
		// Delta as well: each explicitly attached resume input must be readable.
		inputs := append(append([]Message(nil), msgs...), native.Delta...)
		var removePolicy func() error
		inv.args, removePolicy, err = claudeAttachmentReadArgs(inv.args, inputs, removeArtifact, native.OnQuestion != nil)
		if err != nil {
			return cliInvocation{}, nil, errors.Join(fmt.Errorf("%s: launch: prepare file inputs: %w", p.name, err), cleanup())
		}
		removeRoot := cleanup
		cleanup = func() error { return errors.Join(removePolicy(), removeRoot()) }
		if native.OnQuestion != nil || native.OnSteer != nil {
			inv.claudeQuestions = newClaudeQuestionBridge(ctx, id, inv.stdin, native.OnQuestion)
			if native.OnSteer != nil {
				inv.claudeQuestions.steering = newClaudeNativeSteering(inv.claudeQuestions, native.OnSteer)
				inv.args = append(inv.args, "--replay-user-messages")
			}
			inv.stdin = inv.claudeQuestions.initialInput()
			inv.args = claudeQuestionArgs(inv.args)
		}
	}
	return inv, cleanup, nil
}

// claudeNativeFlags are the flags of every call in a Claude native session,
// so a resume keeps the session's tools, policy and root.
func (p *cliProvider) claudeNativeFlags(system string, native NativeSessionRequest, managed bool, removeArtifact func(string) error) ([]string, string, func() error, error) {
	flags := claudePrintFlags()
	if managed && native.Imported {
		flags = append(flags, "--safe-mode", "--strict-mcp-config", "--permission-prompts", "none")
	}
	if !managed || native.Imported {
		return flags, "", func() error { return nil }, nil
	}
	// As in a one-shot managed call, the host's root is Claude's system
	// prompt. Claude records it once per session and replays that record
	// on resume, so the host keeps it byte-identical for a session's life.
	rootPath, removeRoot, err := cliInstructionFile("claude", system, removeArtifact)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%s: launch: prepare instructions: %w", p.name, err)
	}
	cleanup := func() error {
		if err := removeRoot(); err != nil {
			return fmt.Errorf("%s: cleanup Claude instruction file: %w", p.name, err)
		}
		return nil
	}
	flags = append(flags, "--system-prompt-file", rootPath, "--safe-mode", "--strict-mcp-config", "--permission-prompts", "none")
	return flags, rootPath, cleanup, nil
}

// nativeDeltaText renders a resume delta: every message is new input for the
// native session, so the raw contents are joined by blank lines, without role
// labels or history markers (Claude and Codex merge roles in any case).
func nativeDeltaText(delta []Message) string {
	parts := make([]string, 0, len(delta))
	for _, message := range delta {
		parts = append(parts, message.Content)
	}
	return strings.Join(parts, "\n\n")
}

// nativeSessionLabel is the display name of a new Claude session in the user's
// session list. It travels as one argv value, so control characters are
// dropped, its length is bounded and it never starts with a dash.
func nativeSessionLabel(label string) string {
	label = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, label))
	label = strings.TrimSpace(label[:runeBoundaryBefore(label, nativeLabelBytes)])
	switch {
	case label == "":
		return "Multidex"
	case strings.HasPrefix(label, "-"):
		return "Multidex " + label
	}
	return label
}

// prepareNativeWorkspace creates a native workspace (or AGY's schema directory
// beside it) and keeps it private to the current user, as the one-call worker
// directories are. Multidex never removes it. A symlink or reparse point is
// refused rather than followed.
func prepareNativeWorkspace(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("native workspace %q is not a plain directory", dir)
	}
	return protectCLIIsolationPath(dir, true)
}

func prepareNativeRequestWorkspace(native NativeSessionRequest) error {
	if !native.Imported {
		return prepareNativeWorkspace(native.WorkDir)
	}
	// Read the original workspace without creating it or rewriting its ACLs.
	info, err := os.Stat(native.WorkDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("imported native workspace is not a directory")
	}
	if filepath.Clean(native.ArtifactDir) == filepath.Clean(native.WorkDir) {
		return fmt.Errorf("imported artifacts must be outside the original workspace")
	}
	return prepareNativeWorkspace(native.ArtifactDir)
}

// A changed environment/profile must not turn an exact UUID into a different
// physical store. This metadata check starts no agent process or generation.
func (p *cliProvider) verifyImportedNativeProfile(ctx context.Context, native NativeSessionRequest) error {
	archive, err := agentkit.OpenDefaultNativeArchive(agentkit.Installation{Kind: agentkit.Kind(p.kind), Path: p.path})
	if err != nil {
		return fmt.Errorf("native resume profile unavailable: %w", err)
	}
	ref := agentkit.NativeSessionRef{Kind: agentkit.CanonicalNativeKind(agentkit.Kind(p.kind)), ProfileID: native.ProfileID, ID: native.ID}
	descriptor, err := archive.DescribeSession(ctx, ref)
	if err != nil {
		return fmt.Errorf("native resume source unavailable in its original profile: %w", err)
	}
	return validateImportedNativeDescriptor(native, ref, descriptor)
}

func validateImportedNativeDescriptor(native NativeSessionRequest, ref agentkit.NativeSessionRef, descriptor agentkit.NativeSessionDescriptor) error {
	if descriptor.Ref != ref || descriptor.Parent != nil || !descriptor.Capabilities.ResumeExact && ref.Kind != agentkit.KindCursor {
		return fmt.Errorf("native resume source identity changed since connection")
	}
	if descriptor.Cwd != "" && !agentkit.SameWorkingDirectory(descriptor.Cwd, native.WorkDir) {
		return fmt.Errorf("native resume workspace changed since import")
	}
	return nil
}

// prepareAgyNativeSchema keeps AGY's response schema in a private directory
// beside the native workspace ("<workspace>.schema"), never among its temporary
// input copies. The file is rewritten only when its bytes differ.
func prepareAgyNativeSchema(workDir string) (string, error) {
	dir := filepath.Clean(workDir) + ".schema"
	if err := prepareNativeWorkspace(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "response-schema.json")
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		if current, err := os.ReadFile(path); err == nil && string(current) == agyResponseSchema {
			return path, nil
		}
	}
	file, err := os.CreateTemp(dir, "response-schema-*.tmp")
	if err != nil {
		return "", err
	}
	temp := file.Name()
	_, writeErr := file.WriteString(agyResponseSchema)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	return path, nil
}

// nativeSessionUnconfirmed marks a result with no proof of its native
// conversation id. No reply is released; the binding cannot be reused.
type nativeSessionUnconfirmed struct{}

func (nativeSessionUnconfirmed) Error() string {
	return agentkit.ErrNativeSessionUnavailable.Error() + " (id_missing)"
}
func (nativeSessionUnconfirmed) Unwrap() error { return agentkit.ErrNativeSessionUnavailable }

// nativeFailureReason is the stable reason token of a session failure.
func nativeFailureReason(err error) string {
	var failure *agentkit.SessionFailure
	if errors.As(err, &failure) {
		return failure.Reason
	}
	if errors.As(err, new(nativeSessionUnconfirmed)) {
		return "id_missing"
	}
	return ""
}

// nativeWatch checks one native attempt's session identity while it runs.
// Every stdout frame passes through AgentKit's observer before the parser
// reads it, and AGY's stderr through the not-found watcher. The first failure
// cancels the launch, so a CLI that answered from another session spends no
// further tokens, and its output never reaches the caller: deltas are held
// until the attempt's id is confirmed and dropped if it never is.
type nativeWatch struct {
	kind      agentkit.Kind
	resume    bool
	requireID bool
	observer  *agentkit.SessionObserver
	onID      func(string) error
	forward   func(string)

	mu       sync.Mutex
	cancel   context.CancelFunc
	expected string // the addressed id, or a new session's reported one
	failure  error

	// The delta gate belongs to the parser's goroutine.
	confirmed, forwarded bool
	pending              []string
}

func newNativeWatch(kind agentkit.Kind, resume bool, id string, onID func(string) error, forward func(string)) *nativeWatch {
	return &nativeWatch{kind: kind, resume: resume, observer: agentkit.NewSessionObserver(kind), onID: onID, forward: forward, expected: id}
}

func (w *nativeWatch) bind(cancel context.CancelFunc) {
	w.mu.Lock()
	w.cancel = cancel
	w.mu.Unlock()
}

// fail records the attempt's first failure, stops its process and returns
// whichever failure was recorded first.
func (w *nativeWatch) fail(err error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failure == nil {
		w.failure = err
		if w.cancel != nil {
			w.cancel()
		}
	}
	return w.failure
}

func (w *nativeWatch) err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failure
}

func (w *nativeWatch) boundID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.expected
}

// stdoutLine checks one stdout frame before the parser reads it. A CLI that
// assigns a new session reports its id before any model output; it is
// recorded at once, so even a turn that fails later stays addressable.
func (w *nativeWatch) stdoutLine(line []byte) error {
	if failure := w.err(); failure != nil {
		return failure
	}
	id, first := w.observer.Observe(line)
	if !first {
		return nil
	}
	expected := w.boundID()
	if failure := agentkit.ClassifySessionFailure(w.kind, "", w.observer.IDs(), expected); failure != nil {
		return w.fail(failure)
	}
	if expected == "" {
		id = strings.ToLower(id)
		if agentkit.ValidateNativeID(w.kind, id) != nil {
			return w.fail(fmt.Errorf("the CLI reported a native session id that is not a canonical UUID"))
		}
		w.mu.Lock()
		w.expected = id
		w.mu.Unlock()
		if w.onID != nil {
			if err := w.onID(id); err != nil {
				return w.fail(fmt.Errorf("record native session id: %w", err))
			}
		}
	}
	w.open()
	return nil
}

// stderrLine stops a resume whose diagnostics say the session is gone. AGY
// then only warns and carries on in a new conversation.
func (w *nativeWatch) stderrLine(line string) {
	if !w.resume {
		return
	}
	if failure := agentkit.ClassifySessionFailure(w.kind, line, nil, ""); errors.Is(failure, agentkit.ErrNativeSessionUnavailable) {
		w.fail(failure)
	}
}

func (w *nativeWatch) stderrWatcher(sink *bytes.Buffer) io.Writer {
	return &nativeStderrWatch{watch: w, sink: sink}
}

// Called only after the process and its stderr writer have stopped. A failed
// startup may retry with this watch only while its identity/output gate has
// never opened and neither stream has reported a session failure.
func (w *nativeWatch) preflightUnchanged(diagnostic string) bool {
	return w.err() == nil && !w.confirmed && !w.forwarded && len(w.pending) == 0 && len(w.observer.IDs()) == 0 &&
		agentkit.ClassifySessionFailure(w.kind, diagnostic, nil, w.boundID()) == nil
}

// A known SendUserMessage eligibility refusal can happen after AGY opens the
// existing session stream but before it submits the input. Only an observed,
// unchanged resume is reusable; a create or an unconfirmed ID cannot qualify.
// The caller additionally requires zero usage/turns and no non-init activity.
func (w *nativeWatch) unsubmittedResumeUnchanged(diagnostic string) bool {
	return w.resume && w.boundID() != "" && w.err() == nil && w.confirmed && !w.forwarded && len(w.pending) == 0 && len(w.observer.IDs()) > 0 &&
		agentkit.ClassifySessionFailure(w.kind, diagnostic, w.observer.IDs(), w.boundID()) == nil
}

// Called only after the previous owned process exited and the refusal guard
// passed. Each replacement process must prove the same ID again before any
// output is released. The durable binding and its OnID receipt are untouched.
func (w *nativeWatch) restartRetryAttempt() {
	w.observer = agentkit.NewSessionObserver(w.kind)
	w.confirmed = false
}

// settle decides the attempt once its process has exited: an observed identity
// failure, a session failure in diagnostics, or a successful strict/AGY resume
// without a confirmed ID. Failed unconfirmed attempts retain their original
// error and never release buffered output.
func (w *nativeWatch) settle(diagnostic string, streamErr, waitErr error) error {
	failure := w.err()
	switch {
	case failure == nil && (streamErr != nil || waitErr != nil):
		for _, err := range []error{streamErr, waitErr} {
			if err != nil {
				diagnostic += "\n" + err.Error()
			}
		}
		failure = agentkit.ClassifySessionFailure(w.kind, diagnostic, w.observer.IDs(), w.boundID())
	}
	if failure == nil && w.resume && (w.requireID || w.kind == agentkit.KindAgyCLI) && len(w.observer.IDs()) == 0 {
		if streamErr != nil || waitErr != nil {
			// A startup/terminal failure remains its original error (including
			// authoritative quota evidence). It cannot confirm this session or
			// release buffered output. Successful answers still require an ID.
			w.pending = nil
			return nil
		}
		failure = nativeSessionUnconfirmed{}
	}
	if failure != nil {
		w.pending = nil
		return failure
	}
	w.open()
	return nil
}

// delta holds output until the attempt's session is confirmed.
func (w *nativeWatch) delta(text string) {
	if !w.confirmed {
		w.pending = append(w.pending, text)
		return
	}
	w.emit(text)
}

func (w *nativeWatch) open() {
	if w.confirmed {
		return
	}
	w.confirmed = true
	pending := w.pending
	w.pending = nil
	for _, text := range pending {
		w.emit(text)
	}
}

func (w *nativeWatch) emit(text string) {
	w.forwarded = w.forwarded || text != ""
	if w.forward != nil {
		w.forward(text)
	}
}

// nativeStderrLineLimit bounds one buffered stderr line of the watcher; the
// whole stderr is still kept for the turn's diagnostics.
const nativeStderrLineLimit = 64 << 10

// nativeStderrWatch copies a native attempt's stderr for its diagnostics and
// hands each complete line to the watch while the process runs.
type nativeStderrWatch struct {
	watch   *nativeWatch
	sink    *bytes.Buffer
	partial []byte
}

func (s *nativeStderrWatch) Write(chunk []byte) (int, error) {
	s.sink.Write(chunk)
	s.partial = append(s.partial, chunk...)
	for {
		end := bytes.IndexByte(s.partial, '\n')
		if end < 0 {
			break
		}
		s.watch.stderrLine(string(s.partial[:end]))
		s.partial = s.partial[end+1:]
	}
	if len(s.partial) > nativeStderrLineLimit {
		s.watch.stderrLine(string(s.partial))
		s.partial = s.partial[:0]
	}
	return len(chunk), nil
}
