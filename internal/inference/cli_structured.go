// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// This envelope belongs only to the AGY transport; the agent receives the exact
// unwrapped reply, including any Multidex tool-call JSON. It is not a public
// StructuredOutput contract and cannot be supplied through a worker packet.
const agyResponseSchema = `{"type":"object","additionalProperties":false,"properties":{"response":{"type":"string","minLength":1}},"required":["response"]}`

func buildAgyStructuredInvocation(fullPrompt, schemaPath string, attachments bool, version string) (agyInvocation, error) {
	if err := agyManagedVersionError(version); err != nil {
		return agyInvocation{}, err
	}
	fullPrompt = agyStructuredPreambleFor(attachments) + fullPrompt
	if err := validateAntigravityIntake(fullPrompt); err != nil {
		return agyInvocation{}, err
	}
	stdin, err := agyStreamInput(fullPrompt)
	if err != nil {
		return agyInvocation{}, err
	}
	return agyInvocation{args: agyStructuredFlags(schemaPath), stdin: stdin, streamJSON: true}, nil
}

// agyStructuredFlags keep AGY inside its sandbox under request-review in its
// default agent mode with slash commands off, one NDJSON message in and the
// host's schema out. Callers first refuse an AGY too old for the per-run
// settings (agyManagedVersionError).
func agyStructuredFlags(schemaPath string) []string {
	return []string{"--sandbox", "--disable-slash-commands", "--print-timeout", "24h", "--settings", agySessionSettings,
		"--input-format", "stream-json", "--output-format", "stream-json", "--json-schema", schemaPath}
}

// agyManagedVersionError refuses a managed turn on an AGY older than the
// per-run settings support. Its own settings.json would then decide the agent
// mode: with toolPermission request-review the init check passes, while a
// persisted Auto or accept-edits mode approves edits (and safe commands)
// inside the turn, in an imported session the user's real project. Init does
// not report that mode, so the only safe answer is to refuse.
func agyManagedVersionError(version string) error {
	if agyAcceptsSessionSettings(version) {
		return nil
	}
	return &AntigravityVersionError{Version: strings.TrimSpace(version)}
}

// AntigravityVersionError refuses a managed turn before launch: the detected
// Antigravity CLI is too old to pin its review boundary for one run. Like
// AntigravityIntakeError it proves nothing was dispatched; callers still check
// the native attempt's receipt before keeping the session it would continue.
type AntigravityVersionError struct {
	Version string
}

func (e *AntigravityVersionError) Error() string {
	return fmt.Sprintf("Antigravity CLI %s cannot pin request-review and its default agent mode for a managed turn; update Antigravity CLI to 1.4.12 or newer. "+
		"Multidex checks the version again when the agy executable changes; Settings > Environment > Refresh detects it at once", e.Version)
}

// agySessionSettings pins the review boundary of a managed turn for this one
// run (AGY never saves --settings). A user who keeps toolPermission
// always-proceed, blanket allow rules such as command(*) or an Auto agent mode
// for interactive work would otherwise make AGY report another permission
// mode, or approve actions itself inside the turn:
//   - toolPermission request-review, so an action needing review is denied;
//   - agentMode "" selects AGY's default (Agent) mode: a persisted "auto" or
//     "accept-edits" approves edits and safe commands without review. --mode
//     cannot name the default, and --settings rejects "default" and "agent"
//     (AGY 1.5.1 and 1.5.2), so the empty value is the one that resets it;
//   - an empty allow list drops settings.json allow rules. AGY merges the
//     nested lists, so the user's own deny and ask rules stay in force: an
//     empty deny or ask list could only lift a restriction. Grants AGY keeps
//     outside settings.json (shared Antigravity and project grants) are the
//     user's own approvals and still apply.
const agySessionSettings = `{"toolPermission":"request-review","agentMode":"","permissions":{"allow":[]}}`

var agyVersionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:[-+][0-9A-Za-z.-]+)?$`)

// agyAcceptsSessionSettings reports whether the detected AGY takes --settings:
// 1.4.12 is the oldest release verified to. An unreported or unparsable
// version is assumed current, since AGY updates itself; a release that turns
// out not to know the flag rejects the run instead of running it unpinned.
func agyAcceptsSessionSettings(version string) bool {
	parts := agyVersionPattern.FindStringSubmatch(strings.TrimSpace(version))
	if parts == nil {
		return true
	}
	minimum := [3]int{1, 4, 12}
	for i, want := range minimum {
		got, err := strconv.Atoi(parts[i+1])
		if err != nil {
			return true
		}
		if got != want {
			return got > want
		}
	}
	return true
}

// agyStreamInput encodes one user message as AGY's NDJSON stdin event.
func agyStreamInput(content string) (string, error) {
	input := struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}{Event: "user"}
	input.Message.Content = content
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	return string(raw) + "\n", nil
}

// Use only the native structured result, never fenced prose, intermediate
// responses, tool results, or a schema-shaped fragment emitted before failure.
func structuredCLIResult(raw json.RawMessage, onDelta func(string)) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > 64<<10 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return "", fmt.Errorf("CLI result is missing its bounded structured_output object")
	}
	value := string(trimmed)
	if onDelta != nil {
		onDelta(value)
	}
	return value, nil
}

func sameStructuredSchema(raw json.RawMessage, output *StructuredOutput) bool {
	var observed, expected any
	schema := json.RawMessage(agyResponseSchema)
	if output != nil {
		schema = output.Schema
	}
	return json.Unmarshal(raw, &observed) == nil && json.Unmarshal(schema, &expected) == nil && reflect.DeepEqual(observed, expected)
}

// presentJSON reports whether an optional protocol field carries a value.
func presentJSON(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null", "{}", "[]":
		return false
	}
	return true
}

// agyNativeActionLimit bounds how many distinct native action names one AGY
// turn keeps for diagnostics.
const agyNativeActionLimit = 16

// agyNativeAction is one action AGY attempted inside its CLI sandbox, named
// only by a sanitized vocabulary token (cliVocabularyName); its arguments and
// output are never kept.
type agyNativeAction struct {
	name   string
	denied bool // listed in the result's denied_actions
}

// agyStructuredTurn is one parsed managed AGY turn. reply is set only once the
// terminal SUCCESS result passed every host check; actions names the native
// actions AGY attempted or had denied on the way, for diagnostics only.
type agyStructuredTurn struct {
	reply       string
	usage       *CompletionUsage // the last model step's, when reported
	actions     []agyNativeAction
	moreActions bool // further distinct names were dropped at the bound
}

// noteAction records one native action name, sanitized, deduplicated and
// bounded. A name both attempted and denied is kept once, marked denied.
func (t *agyStructuredTurn) noteAction(name string, denied bool) {
	name = cliVocabularyName(strings.ToLower(name))
	for index := range t.actions {
		if t.actions[index].name == name {
			t.actions[index].denied = t.actions[index].denied || denied
			return
		}
	}
	if len(t.actions) >= agyNativeActionLimit {
		t.moreActions = true
		return
	}
	t.actions = append(t.actions, agyNativeAction{name: name, denied: denied})
}

// nativeActionSummary lists the recorded action names for one diagnostic log
// line, e.g. "view_file, run_command (denied)", or "" when there were none.
func (t agyStructuredTurn) nativeActionSummary() string {
	if len(t.actions) == 0 {
		return ""
	}
	parts := make([]string, 0, len(t.actions)+1)
	for _, action := range t.actions {
		if action.denied {
			parts = append(parts, action.name+" (denied)")
		} else {
			parts = append(parts, action.name)
		}
	}
	if t.moreActions {
		parts = append(parts, "...")
	}
	return strings.Join(parts, ", ")
}

// agyStepCompacting reports whether a step_update shows AGY's own context
// compaction in progress. AGY sends its checkpoint step with state ACTIVE
// while it summarizes and DONE or ERROR once that has finished; AGY 1.2.10
// print mode only ever emits the finished checkpoint, which is not progress.
func agyStepCompacting(stepType, state string) bool {
	return stepType == "checkpoint" && state == "ACTIVE"
}

// agyStepAction names the native action a step_update reports, if any. AGY's
// own service steps and its built-in finish operation are not actions.
func agyStepAction(stepType, toolName string, toolInfo, subagent json.RawMessage) (string, bool) {
	if stepType == "subagent" || presentJSON(subagent) {
		return "subagent", true
	}
	// AGY 1.1.27 can report its built-in final-answer operation as tool_name
	// finish rather than step_type finish.
	if stepType == "finish" || stepType == "tool" && toolName == "finish" {
		return "", false
	}
	if toolName != "" {
		return toolName, true
	}
	if stepType == "tool" || presentJSON(toolInfo) {
		return "tool", true
	}
	switch stepType {
	case "user_input", "agent_response", "system_message", "error_message", "checkpoint":
		return "", false
	}
	// AGY files every payload outside its tool allowlist under "unknown"
	// (service notices and unreviewed actions alike); any other value is newer
	// vocabulary. Both are named by their step type.
	return stepType, true
}

// agyDeniedActionName names one denied_actions entry by its first vocabulary
// field; arguments are never read.
func agyDeniedActionName(entry json.RawMessage) string {
	if name := jsonString(entry); name != "" {
		return name
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(entry, &fields) == nil {
		for _, key := range []string{"tool_name", "tool", "name", "action", "display_name", "step_type", "type"} {
			if name := jsonString(fields[key]); name != "" {
				return name
			}
		}
	}
	return "unnamed"
}

// AGY 1.2.x can report SUCCESS with no response after headless policy denied
// a required native action. That is a terminal failure, not malformed output
// to accept or an instruction to relax the host's response schema.
type agyPermissionDeniedError struct{ actions string }

func (e *agyPermissionDeniedError) Error() string {
	return "Antigravity native tool permission denied; no valid structured response was produced (" + e.actions + ")"
}

// parseAgyStructuredEvents reads AGY's stream-json vocabulary (AGY 1.2.x
// steps.DeriveStepType) for a managed turn. The boundary is AGY's own: it runs
// with --sandbox in a private working directory (a fresh one per call, or a
// native conversation's stable host workspace) containing only declared input
// copies and any response schema. Initialization must report
// permission_mode request-review, so an action needing review is denied by
// AGY itself and listed in the result's denied_actions. Inside that boundary
// every step is informational and never ends the turn: service steps (context
// compaction, system notices, recoverable error messages such as "your
// response was cut off, continue"), native tool and subagent steps, steps AGY
// labels "unknown" and any newer step type. Native actions and denied_actions
// are only recorded by sanitized name for diagnostics. The terminal result
// decides: a non-SUCCESS status reports AGY's own error, and a SUCCESS must
// carry the exact host schema and response envelope. A second init, an event
// outside the vocabulary or a missing result still fails the turn. A failed
// turn keeps the recorded actions but never a reply.
func parseAgyStructuredEvents(r io.Reader, output *StructuredOutput, compaction *compactionProgress) (agyStructuredTurn, error) {
	return parseAgyStructuredEventsWatched(r, output, compaction, nil)
}

// parseAgyStructuredEventsWatched also hands every complete event to watch
// before reading it (a native session's identity check); a watch error ends
// the turn as its only outcome, with no reply.
func parseAgyStructuredEventsWatched(r io.Reader, output *StructuredOutput, compaction *compactionProgress, watch func([]byte) error) (agyStructuredTurn, error) {
	defer compaction.set(false)
	initialized := false
	var turn agyStructuredTurn
	errOmittedInit := fmt.Errorf("Antigravity host completion omitted initialization")
	// handle consumes one stream line and reports whether the turn ended.
	handle := func(line []byte, oversized bool) (bool, error) {
		if oversized {
			// A native tool step can carry a large output. Only the result
			// decides the turn, so any other oversized line is skipped.
			if bytes.Contains(line, []byte(`"event":"result"`)) {
				return true, fmt.Errorf("Antigravity structured result exceeded the %d MiB stream line limit", cliStreamLineLimit>>20)
			}
			if !initialized {
				return true, errOmittedInit
			}
			// Only a step may be skipped unread: a second init or an event
			// outside the vocabulary must fail even when it is oversized.
			if !bytes.Contains(line, []byte(`"event":"step_update"`)) {
				return true, fmt.Errorf("Antigravity structured stream contains an oversized non-step event")
			}
			turn.noteAction("oversized_step", false)
			compaction.set(false)
			return false, nil
		}
		var event struct {
			Event string `json:"event"`
			Init  struct {
				PermissionMode string `json:"permission_mode"`
			} `json:"init"`
			Step struct {
				Type     string          `json:"step_type"`
				State    string          `json:"state"`
				Name     string          `json:"tool_name"`
				ToolInfo json.RawMessage `json:"tool_info"`
				Subagent json.RawMessage `json:"subagent_info"`
				Usage    json.RawMessage `json:"usage"`
			} `json:"step_update"`
			Result struct {
				Status     string          `json:"status"`
				Error      json.RawMessage `json:"error"`
				Denied     json.RawMessage `json:"denied_actions"`
				Structured json.RawMessage `json:"structured_output"`
				Schema     json.RawMessage `json:"json_schema"`
			} `json:"result"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return true, fmt.Errorf("Antigravity structured stream contains an invalid event")
		}
		switch event.Event {
		case "init":
			if initialized {
				// A second init could carry another permission mode.
				return true, fmt.Errorf("Antigravity host completion requires native request-review permissions, but the CLI initialized twice")
			}
			if mode := event.Init.PermissionMode; mode != "request-review" {
				if mode == "" {
					mode = "none"
				} else if len(mode) > 40 {
					mode = mode[:40]
				}
				return true, fmt.Errorf("Antigravity host completion requires native request-review permissions, but the CLI reported %q; check toolPermission in its settings.json", mode)
			}
			initialized = true
		case "step_update":
			if !initialized {
				return true, errOmittedInit
			}
			step := event.Step
			if name, native := agyStepAction(step.Type, step.Name, step.ToolInfo, step.Subagent); native {
				turn.noteAction(name, false)
			}
			compaction.set(agyStepCompacting(step.Type, step.State))
			if step.Type == "checkpoint" {
				compaction.finished()
			}
			if usage := agyStepUsage(step.Type, step.Usage); usage != nil {
				turn.usage = usage
			}
		case "result":
			compaction.set(false)
			var denials agyStructuredTurn
			if presentJSON(event.Result.Denied) {
				// AGY's request-review policy refused these itself: diagnostics,
				// not a failure.
				var entries []json.RawMessage
				if json.Unmarshal(event.Result.Denied, &entries) != nil {
					entries = []json.RawMessage{nil}
				}
				for _, entry := range entries {
					turn.noteAction(agyDeniedActionName(entry), true)
					denials.noteAction(agyDeniedActionName(entry), false)
				}
			}
			if event.Result.Status != "SUCCESS" {
				return true, newAgyResultError(event.Result.Status, jsonString(event.Result.Error))
			}
			if !initialized {
				return true, errOmittedInit
			}
			if !sameStructuredSchema(event.Result.Schema, output) {
				return true, fmt.Errorf("Antigravity structured result schema differs from the host contract")
			}
			var reply string
			var err error
			if output == nil {
				reply, err = agyResponseResult(event.Result.Structured, nil)
			} else {
				reply, err = structuredCLIResult(event.Result.Structured, nil)
			}
			if err != nil {
				if summary := denials.nativeActionSummary(); summary != "" {
					return true, &agyPermissionDeniedError{actions: clipDiagnosticHead(summary)}
				}
				return true, err
			}
			turn.reply = reply
			return true, nil
		default:
			return true, fmt.Errorf("Antigravity host completion emitted an unsupported event %q", cliVocabularyName(event.Event))
		}
		return false, nil
	}
	ended := false
	var outcome error
	readErr := forEachStreamLine(r, cliStreamLineLimit, func(line []byte, oversized bool) bool {
		if watch != nil && !oversized {
			if err := watch(line); err != nil {
				ended, outcome = true, err
				return false
			}
		}
		ended, outcome = handle(line, oversized)
		return !ended
	})
	switch {
	case ended && outcome == nil:
		return turn, nil
	case !ended && readErr != nil:
		outcome = fmt.Errorf("read structured stream: %w", readErr)
	case !ended:
		outcome = fmt.Errorf("Antigravity host completion: %w", ErrIncompleteResponse)
	}
	turn.reply = ""
	return turn, outcome
}

func agyResponseResult(raw json.RawMessage, onDelta func(string)) (string, error) {
	var envelope map[string]json.RawMessage
	var reply string
	if len(raw) > 4<<20 || json.Unmarshal(raw, &envelope) != nil || len(envelope) != 1 ||
		json.Unmarshal(envelope["response"], &reply) != nil || strings.TrimSpace(reply) == "" {
		return "", fmt.Errorf("Antigravity result is missing its exact response envelope")
	}
	if onDelta != nil {
		onDelta(reply)
	}
	return reply, nil
}

func streamClaudeStructuredEvents(r io.Reader, onDelta func(string), compaction *compactionProgress) (string, error) {
	defer compaction.set(false)
	var result json.RawMessage
	var resultErr error
	seen := false
	readErr := forEachStreamLine(r, cliStreamLineLimit, func(line []byte, oversized bool) bool {
		if oversized {
			if bytes.Contains(line, []byte(`"type":"result"`)) {
				resultErr = fmt.Errorf("Claude structured result exceeded the %d MiB stream line limit", cliStreamLineLimit>>20)
			}
			return true
		}
		var event struct {
			Type string `json:"type"`
			claudeResult
			Status     json.RawMessage `json:"status"`
			Structured json.RawMessage `json:"structured_output"`
		}
		if json.Unmarshal(line, &event) != nil {
			return true
		}
		switch {
		case event.Type == "system" && event.Subtype == "status":
			compaction.set(jsonString(event.Status) == "compacting")
			return true
		case event.Type == "system" && event.Subtype == "compact_boundary", event.Type == "stream_event":
			compaction.set(false)
			return true
		case event.Type != "result":
			return true
		}
		if seen || event.IsError == nil {
			resultErr = fmt.Errorf("Claude structured memory job did not complete successfully")
		} else if message := event.failure(); message != "" {
			// The cause comes from result/errors[]; structured_output is never
			// part of an error.
			resultErr = fmt.Errorf("Claude structured memory job failed: %s", message)
		}
		seen, result = true, event.Structured
		return true
	})
	if readErr != nil {
		return "", fmt.Errorf("read structured stream: %w", readErr)
	}
	if resultErr != nil {
		return "", resultErr
	}
	if !seen {
		return "", fmt.Errorf("Claude structured memory job: %w", ErrIncompleteResponse)
	}
	return structuredCLIResult(result, onDelta)
}

// agyStepUsage reads the usage of one model step. Unlike the result's
// conversation-wide totals it measures a single request, so its input is the
// conversation's current context occupancy; like Gemini's prompt count it
// already includes the cached share.
func agyStepUsage(stepType string, raw json.RawMessage) *CompletionUsage {
	if stepType != "agent_response" || !presentJSON(raw) {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil
	}
	input := optionalUsageCount(fields["input_tokens"])
	if input == nil || *input == 0 {
		return nil
	}
	usage := &CompletionUsage{Source: "agy.step_usage", Precision: "reported", InputTokens: input,
		CacheReadTokens: optionalUsageCount(fields["cache_read_tokens"]),
		OutputTokens:    optionalUsageCount(fields["output_tokens"]), ContextTokens: input}
	if usage.CacheReadTokens != nil && *usage.CacheReadTokens > *input {
		usage.CacheReadTokens = nil
	}
	return usage
}
