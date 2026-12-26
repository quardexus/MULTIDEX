# LLM context windows and compaction

> Historical baseline document describing context-window and compaction design notes. For the current rebuilt runtime contract, see [agent-architecture.md](agent-architecture.md).

Status: runtime behavior updated for the 0.6.128 release. The provider reference
matrix below records documentation checked on 2026-08-09; it is not a fresh
verification of every provider's current API. Multidex compaction applies to
direct LLM providers. Coding-agent CLIs keep their own context lifecycle;
session profile selection and exact-history tools also apply to CLI sessions.

Optional [Smart Memory](smart-memory.md) is separate from both the raw archive
and provider context optimization. It is disabled by default.

Provider metadata now distinguishes an independent input ceiling from a
shared input/output window. Output reserve is subtracted only from a shared
window; when both limits exist, both apply. Optional completed-call usage from
Ollama, OpenAI-compatible APIs, and Anthropic remains separate from capacity
and live progress. Missing counters remain unknown; cached tokens are already
included in total input and must not be added again.

## Instructions follow the current action

The system prompt is frozen for an existing session. Requested instruction
topics are ordinary platform records; an update does not silently replace
previously delivered messages or inject a new contract into an old root.

Ordinary public capability and backend lifecycle calls attach the `control`
topic when needed, including in a conversation with a pinned edit target.
They do not automatically attach DOM tools or the API authoring contract.
Browser inspection can attach `debug-tools`; explicit topic requests remain
available. Headless post-build verification keeps its existing
`control`/`mdx-api` handoff. Reusing an already delivered topic adds no new
instruction record.

A completed plain answer does not require selecting an application merely
because the question contains edit-related words, such as "reference update".
An explicit user choice or a model-requested edit contract still requires the
selector. Actual build directives and state-changing tools keep their target
checks. This applies to both V1 and V2.

Requesting `create` is not itself a build objective. The conditional handoff
preserves the actual user objective without categorically rejecting an
explicit request to create a service. It does not add another intent classifier.

## Three different numbers

Multidex must never collapse these values into one ambiguous "context size":

- `model_max_input` is the model's theoretical input limit;
- `runtime_context` is the window actually allocated by the running backend;
- `current_input` is the size of the exact request wire sent for this call.

Every value carries `source` and `exactness` (`exact`, `estimate`, or
`unknown`). A percentage is valid only when `current_input` and the selected
denominator use the same model, tokenizer, wire shape, and runtime allocation.
Cumulative account/session billing usage is never a context-fill numerator.

Suggested backend record:

```text
ContextSnapshot {
  provider_kind, model_id,
  model_max_input, model_max_output, runtime_context,
  current_input, cached_input, cache_write, output, reasoning,
  scope, source, exactness, final, compaction
}
```

## Per-turn UI orientation

Messages sent from the Agent panel carry a small `ui_context` observation
captured synchronously when the user presses Send. The service converts it to
an invisible `[platform]` event immediately before the literal user message,
so every provider path—including WaveCut and CLI providers—can distinguish the
selected application from other open tabs without changing the frozen system
prompt.

The observation contains the active shell view (`dashboard`, `library`,
`application`, `engine`, `context-log`, or `settings`), the active application
tab when the application view is visible, and the ordered names of visible
open application tabs. Background capability frames are not tabs. A WaveCut
message queued while the engine loads retains the observation from the
original click rather than recapturing a later screen. The list is bounded to
32 entries; if it must be bounded, the active tab is always retained.

This is orientation data only. It may resolve an explicit reference such as
"this tab", but it never grants module access, approves a tool, independently
asserts that the user requested a change, or overrides the user's words. A new
observation supersedes earlier UI events; unchanged observations are not
duplicated, and compaction preserves only the latest one. Console and isolated
debug calls omit the field because they have no Multidex browser surface.

## Provider matrix

| Provider path | Model maximum | Runtime allocation | Current request usage | Hidden compaction |
|---|---|---|---|---|
| Built-in Bonsai | Engine/model metadata; bundled model currently advertises 262144 | Host load parameter; product default currently 163840 | Exact hosted prefill/cache/decode counters | None |
| Native Ollama | `POST /api/show` model info `*.context_length` | `GET /api/ps[].context_length` | Terminal `prompt_eval_count` / `eval_count`; no documented exact preflight tokenizer endpoint | None |
| Anthropic Messages | `GET /v1/models`: `max_input_tokens`, `max_tokens` | Not separately allocated by the hosted API | `POST /v1/messages/count_tokens` (provider estimate), then streaming input/cache/output usage | Only when explicitly requested through provider context-management features |
| OpenAI | Official model catalog; `/v1/models` does not expose a reliable window | Not separately exposed | Exact Responses `POST /v1/responses/input_tokens`; Chat streaming usage requires `stream_options.include_usage` | Chat Completions does not compact automatically |
| OpenRouter | `GET /api/v1/models[].context_length` | Chosen upstream model/provider | Terminal usage | Context-compression plugin is explicit, but endpoints with windows <=8192 may enable it by default; Multidex must explicitly disable it unless the user selects provider-side lossy compression |
| Gemini | Native `GET /v1beta/models/{model}`: `inputTokenLimit` / `outputTokenLimit` | Hosted, not separately exposed | Native `:countTokens` or compatible terminal usage | No documented implicit compaction for stateless Chat |
| Groq | Model endpoint: `context_window` / `max_completion_tokens` | Hosted, not separately exposed | Terminal usage/cache details; no count endpoint | No Chat prompt truncation/compaction |
| Mistral | `GET /v1/models[].max_context_length` | Hosted, not separately exposed | Official local `mistral-common` tokenizer is an estimate; terminal usage is authoritative after the call | Over-limit requests fail |
| DeepSeek | Current model documentation; do not infer from the retired `deepseek-chat` alias | Hosted, not separately exposed | Terminal usage with `include_usage`; no count endpoint | Provider cache is not compaction |
| xAI | `GET /v1/models[].context_length` | Hosted, not separately exposed | Tokenize service is useful for estimates; terminal usage for the real call | `/v1/responses/compact` is explicit and is not used by the Chat adapter |
| Together | `GET /v1/models[].context_length` | Hosted, not separately exposed | Terminal usage; no count endpoint | Default is an error; `context_length_exceeded_behavior` may reduce output allowance but does not summarize the prompt |
| Perplexity | Official per-model documentation (the models list is insufficient) | Hosted, not separately exposed | Terminal prompt/completion/reasoning/search usage | No documented implicit history compaction |
| LM Studio / Jan / llama.cpp / vLLM / custom OpenAI-compatible | Server/model-specific metadata or a user override | Backend-specific; prefer an authoritative runtime endpoint when present | Parse compatible usage when supplied, otherwise estimate locally | Unknown unless that server documents it; never assume |

## Overflow policy

Multidex now keeps two views of a direct-provider conversation: the unchanged
raw transcript and the bounded inference view. Provider-side truncation is not
a portable contract and can silently remove the exact platform notes that the
module flow depends on, so it is never relied upon.

The implemented product policy is:

1. Probe an authoritative runtime window when available (built-in host and
   Ollama `/api/ps`), then provider model metadata, then a conservative model
   hint/fallback. Count the outbound wire conservatively and label only actual
   runtime allocation as exact. Provider-specific count endpoints can refine
   this estimate without changing the policy.
2. Reserve the configured output allowance and a safety margin before deciding
   that input fits.
3. If one protected message alone cannot fit, fail locally with a clear error;
   do not cut source code or a qbox directive in the middle.
4. When the total history reaches the high-water mark, create a structured LLM
   checkpoint before the provider rejects the call.
5. Keep the full raw transcript unchanged. Only the inference view is replaced
   by `checkpoint + fresh protected tail`.
6. If the denominator is estimated, never show a false exact percentage. An
   explicit provider context-overflow response triggers one more-aggressive
   non-destructive checkpoint attempt before the error is returned.

## Checkpoint contract

Compaction uses its own `compact` generation profile so temperature and other
sampling controls remain independent from chat, control, code, repair, and
icon generation. The checkpoint is validated structured data containing:

- the user's active goal and exact current request;
- accepted constraints and decisions;
- delivered instruction topics and current flow mode;
- target module/version and accepted mutation lineage;
- relevant tool observations, failures, and unresolved work;
- referenced artifacts with stable identifiers.

The following are never summarized away: the trusted system prompt, current
request re-anchor, latest platform `SOURCES` or build-error contract still in
use, active tool contract, and any unclosed qbox fence. Hidden reasoning is
never checkpoint input. A failed/empty/invalid checkpoint leaves the old
inference context intact and surfaces an error; it does not fall back to
middle truncation.

The conversation shows one live status chip while this happens:
`Context optimization…`, which changes in place to `Context optimized`
(localized per active UI language). The terminal UI shows the same state.
CLI and GUI coding agents receive neither the checkpoint nor these events.

## Session profiles and exact history

V1 and V2 use the same compaction algorithm and provide `history.search`,
`history.read` and `history.window` for exact earlier details missing from the current inference
view. Search is literal, case-sensitive and newest first. When `more` is true,
repeat the same query with optional `before_ref` set to the last match's `ref`
to find older matches. Reads use a returned content hash and Unicode character
offsets. Results are bounded to eight search matches per page or 4000 characters
per read. Pagination reads the current history, not a frozen snapshot: a new
ordinary message duplicating a cursor's content can move that boundary. Restart
the search if such messages arrive between pages; retrieval protocol records
are excluded and do not move it. These tools read only the current conversation's
saved messages, excluding hidden reasoning and their own retrieval records.
They make no model request, need no application target and do not switch the
session into control mode. They are available before or after compaction;
retrieval is unnecessary when the needed detail is already in context.

AGY has a separate input-size limit. When a source snapshot exceeds its intake
budget, the adapter can replace large `qbox-file` bodies with a `withheld`
marker containing the original message ref and Unicode read offset. The full
source remains in saved history and can be retrieved with the same bounded
tools in either flow, including when Smart Memory is off. Retrieved source is
an archived snapshot; it does not establish the current installed version.
Edits still use the latest attached SOURCES and existing freshness checks.

For chronological context around a match, `history.window` accepts its zero-based
`index` as `start`, or starts at zero when omitted. `limit` bounds the whole page
to at most 4000 Unicode characters and each page contains at most 16 message
fragments. Continue with the returned `next_cursor` instead of `start`. The cursor
pins the original message-count boundary and validates the current occurrence's
content hash, so concurrent appends cannot make pagination chase its own results.
An altered occurrence reports a stale cursor; a restart with unchanged history
preserves it. Windows retain repeated messages and retrieval protocol records in
order. Private reasoning, the separate frozen system prompt, and RAM diagnostic
traces are not part of this raw-message window. Existing search/read semantics
and V1 capability routing remain unchanged.

The selected `flow: {id, revision}` stays pinned through session restoration
and provider changes. The editor's saved preference affects new UI chats;
legacy creates without `flow` still use V1, or inherit their source session's
profile. The canvas is a separate draft, not an executed graph. See the
[agent architecture contract](agent-architecture.md).

With session persistence enabled, saved conversations survive compaction and
restart without a 24-hour expiry. A compact metadata index lists saved history;
full transcripts load only when a conversation is opened or used as a seed.
The 24-hour idle limit evicts hot sessions from RAM, after a confirmed save,
without deleting their JSON snapshots. Failed or ambiguous saves retain the
current RAM copy. Existing snapshot-size and validation limits still apply.

V2 also requires fresh target observation before UI input and performs a
bounded verification round after eligible frontend edits when native UI is
available. Once its exact target/version and immutable source cache are
attached, V2 receives a short edit topic pointing to the existing EDIT
EXECUTION CONTRACT and SOURCES, without repeating source-selection examples.
V1 and unresolved targets retain the full edit topic; prior messages are not
rewritten.

Before building an edit, both profiles compare its selected source base with
the current installed source. A replaced base is appended as fresh SOURCES and
the model must revise its candidate within the existing repair budget. A saved
candidate for that confirmed replaced base cannot bypass the refresh. An
explicit current request to edit an archived version keeps its existing path;
the install-time version check still applies. Ordinary read-only control does
not require reattaching all source files.

An accepted Stop request leaves a durable platform note in saved history,
including when service shutdown interrupts a turn. The next user request can
explicitly continue the work. The note records cancellation intent; it does
not prove rollback, completion of the provider's shutdown, or exactly-once
execution of arbitrary writes.

Claude Code, Codex CLI, Cursor CLI and Antigravity CLI keep a public conversation in the
CLI's own session. Multidex records the session id, bootstraps a session once
from the visible history and then sends only the new input (`--resume`,
`codex exec resume`, `agent --resume`, `agy --conversation`), from a stable private workspace
per CLI. A session that is unknown or answers from another id is replaced once,
inside the same call, by a new session seeded from the visible history. After
opening history or restarting Multidex, the next user message resumes the same
saved session when its workspace, model, instructions and history still match.
Opening history itself never submits a prompt. After Stop or an interrupted
shutdown, a known session can resume with a historical reconciliation record:
the interrupted goal, confirmed host tool results and accepted user answers,
followed by the new input. The record is context, not a replay of tool calls.
Uncertain input delivery, unconfirmed effects, provider failures, edited history,
or a model or context-basis change require a new session seeded from visible
history. A history that is longer than the model takes is shortened for it: the
largest earlier messages become markers that say how to read them again, then
the oldest ones are left out; every refusal for the length halves the budget. A
connected external conversation is never replaced: after a failed call it goes
on with a record of every turn that it may have missed.
A final turn must be saved before its session binding advances.
Multidex never picks a session by recency,
never forks one and never deletes one; they stay in the CLI's own session list.
Workers, memory jobs and context optimization remain one-shot and isolated.
Legacy GUI bridges keep their existing transcript route; their current
bounded event history does not expose the durable monotonic cursor required
for reliable native continuation after a restart. Inside a native session the CLI's own
compaction decides what the model still sees, so CLI continuity alone does not
measure the effect of Multidex compaction; the dispatch record keeps the exact
input of every call.

## Temporary provider failures

OpenAI-compatible, native Ollama and Anthropic adapters classify transport and
API failures. A confirmed temporary failure can receive one additional
inference request per logical answer, with a cancellable delay normally of
one second. A short `Retry-After` is respected; a delay above five seconds
makes the failure ineligible for this short retry. Cancellation, authentication,
missing-model and quota errors do not trigger blind retries.

The failed attempt's partial output is discarded; an already accepted length
continuation prefix and executed-tool records remain intact. Retrying inference
does not rerun the tool loop. Checkpoint creation likewise has one transport
retry for its transaction; a provider error is not treated as invalid summary
JSON. Existing bounded schema repair and generation-safety recovery remain
separate. Built-in engine and CLI recovery receive no duplicate retry layer.

## Repetition safety

Direct LLM conversation/task streams have independent detectors for visible text and reasoning.
They normalize case and whitespace and look for three copies of a credible
token cycle, with a bounded detector window. Long constant or two-token runs
have stricter repetition and text-size thresholds. Ordinary long reasoning has
no special cutoff; this mechanism never disables thinking or changes effort.

A detected cycle cancels only that provider attempt and clears its rejected
draft. Up to two retries start from the same authoritative context plus one
call-local retry note; rejected output is never appended to the next prompt.
The sampling profile steps up to `loop_recovery` and `loop_recovery_hot`, or
the corresponding `agent_loop_recovery` profiles for tool-capable turns. A
recovery already at a hotter tier never steps back down. The loop budget
survives automatic context maintenance and resets for the next logical
generation. A user Stop, provider refusal or filtering prevents automatic
retry. Persistent repetition ends with an explicit error.

Each attempt keeps its own raw diagnostic archive. `Turn.loop_recoveries`
records the failed call ID, tool boundary, time and requested retry temperature,
so both the main GUI and embedded agent UI can retain the warning marker after
restart. Rejected reasoning remains a collapsed archive disclosure beside that
marker, outside model context. Ready-made CLI agents retain their native
execution loop and are not replayed by this host recovery.
Private `compact` transactions retain their separate validation and retry
policy; they do not acquire this answer-generation retry layer.

Text retries never replay tools. The separate tool-effect guard blocks an
identical mutation after success or an ambiguous outcome, including a timeout
that may have occurred after execution. A confirmed failure before execution
can be corrected or retried. Repeated identical discovery/read results have a
separate bounded recovery; fresh result pages and dynamic polling remain
usable. All operations still consume the existing tool and turn budgets.

## Browser visibility diagnostics

Module-scoped debug `snapshot` and `query` implicitly call `app.open`: they
activate the target iframe and may reload it for debug instrumentation,
including in 0.7.54 and earlier. Do not use them to observe a live black-screen
or restore failure. Capture screenshot/UI Automation evidence first, without
activating or reloading the app; these diagnostic actions can remove the symptom.

`app.open` reports successful navigation separately from the shell iframe's
layout. Its `frame` field contains the current shell `section`, iframe `active`
and `connected` flags, and rounded `width`/`height`. An opened app is not proof
that its content is visible. Compare these fields with a subsequent inspect's
child viewport and element rectangles.

Operator debug UI actions preserve the implicit opening snapshot as
`frame_on_open`, alongside the action result. It describes the frame before
the action, not its state after a click or scroll. This adds no new action or
retry. Measuring a rectangle can force browser layout; a failure disappearing
under observation does not by itself identify or fix its cause.

Script approval appears as a short-lived card in the conversation. It does not
block the WebView message loop. If unanswered, it expires before execution and
returns a known refusal, allowing the agent to continue with ordinary DOM
tools. Approval is tied to the exact pending request, session, target and host
deadline; a late decision or a changed conversation cannot execute it.

## Primary references

- [OpenAI token counting](https://developers.openai.com/api/docs/guides/token-counting)
- [Anthropic token counting](https://platform.claude.com/docs/en/build-with-claude/token-counting)
- [Anthropic model limits](https://platform.claude.com/docs/en/api/models/list)
- [OpenRouter models](https://openrouter.ai/docs/api/api-reference/models/get-models)
- [OpenRouter message transforms](https://openrouter.ai/docs/guides/features/message-transforms)
- [Gemini models](https://ai.google.dev/api/models) and [token counting](https://ai.google.dev/api/tokens)
- [Groq API/model reference](https://console.groq.com/docs/api-reference)
- [Mistral model endpoint](https://docs.mistral.ai/api/endpoint/models)
- [DeepSeek API documentation](https://api-docs.deepseek.com/)
- [xAI model reference](https://docs.x.ai/developers/rest-api-reference/inference/models)
- [Together model reference](https://docs.together.ai/reference/models)
- [Perplexity Sonar models](https://docs.perplexity.ai/docs/sonar/models/sonar)
- [Ollama context length](https://docs.ollama.com/context-length), [model details](https://docs.ollama.com/api-reference/show-model-details), and [running models](https://docs.ollama.com/api/ps)
