# Multidex agent architecture

Multidex is a digital control center. Dexus hosts installed modules; modules
expose declared capabilities to each other and to the panel agent. The agent
uses those capabilities, builds supported applications and keeps optional shared
memory. A model provider supplies inference inside this host-owned workflow.

This guide describes the current implementation. The previous agent baseline
and research plans are historical evidence; their V1/V2 routes and prompt
formats are not the current conversation API.

## One request through the system

```text
Desktop conversation UI
  -> conversation API and durable turn
  -> current root of the pinned profile + instruction topics + working history + optional Smart Memory announcement
  -> inference provider
  -> ordinary answer OR one Multidex tool request
  -> core tool / app bus / source-build-install / live UI
  -> durable receipt -> next model call or final answer
```

1. [Server startup](../internal/api/server.go) initializes embedded Dexus,
   provider connections and the application bus before
   [conversations](../internal/api/conversations.go). The normal
   [conversation host](../internal/api/conversation_host.go) uses `tools/8`.
   Disabling the bus leaves plain chat available. A build workspace failure
   leaves chat, application discovery and live UI tools available.
2. `POST /api/v1/agent/sessions` creates a conversation.
   `POST /api/v1/agent/sessions/{id}/messages` durably accepts a turn with a
   request ID. The [service](../internal/agent/service.go) owns execution and
   cancellation; a disconnected HTTP observer does not create another run.
3. The conversation's saved profile supplies its base system prompt and tool mode.
   The [root assembler](../internal/agent/instructions_build.go)
   adds the platform action index and small bootstrap contracts.
   `instructions.read` supplies the selected topic and authoritative schemas
   when needed. Dynamic application contracts come from `apps.describe`.
4. The [tool loop](../internal/agent/tools.go) interprets either an ordinary
   answer or one `tool_call` JSON object that is, or ends, the reply. Managed
   inference must
   use the Multidex action surface; a CLI runner's filesystem or shell tools
   are not an alternative application builder. The host validates a request,
   saves its intent before dispatch and returns the actual receipt to the model.
5. Correctable failures return to the current turn. Uncertain effects remain
   uncertain and are not blindly replayed. Large saved results are read with
   `results.read`; repeating a write is not a way to retrieve its output.

Tool execution has no per-turn action-count limit, including conversations with
older saved profiles. The legacy `tool_action_limit` field remains readable for
profile compatibility but is ignored during execution; configuration updates
write zero. Cancellation and actual provider or tool failures remain effective.

Tool cards are collapsed by default. Expanding a card shows its saved request
and receipt; long payloads are read from the conversation journal without
dispatching the tool again. Corrected response-format attempts retain their
diagnostics, while failed or uncertain tool effects remain visibly distinct.
Consecutive collapsed cards wrap into rows; an expanded inspector takes the
available row width and moves adjacent cards without rebuilding their DOM.
Consecutive assistant content within a host turn shares one bubble across
model completions, including older steps without completion IDs. Ordinary text
occupies its own line between inline tools; the final reply continues in that
bubble. Each thinking spoiler remains anchored to its own completion's tool
boundary, preserving the source order. Interleaved user input, questions and
recovery notices remain explicit boundaries. Updates retain existing nodes,
expanded inspectors and inner scroll positions in both main and child views.

In tools/8 a reply may explain a call before making it: one complete, unquoted
JSON call at the very end of the reply runs, and the text before it stays in the
chat. A reply that is nothing but one call in a code fence runs too. Everything
else is not executed: a call followed by more text, several calls, a call after
an "Example:" line, and calls that remove or cancel something when text or a
fence surrounds them. The host records a rejected step without an intent and
asks the model to send a whole-message call, or to fence a quoted example.
Inline, quoted, indented and nested JSON, and a fenced call among other text,
remain text. This uses the response-format correction guard; after three
consecutive corrections, the final explanation cannot dispatch another tool. The
original
provider answer stays in the archive and native runners resume the same session
with just the new observation. Older tool modes retain their existing boundary.
A local Ollama model gets this boundary as a decoding constraint. Its
tool-protocol calls (`Request.ManagedTools`) carry a JSON schema (`format`)
that admits exactly one object per reply: `{"call":{"name":...,"params":{...}}}`
or `{"answer":...}`, and the system text ends with that rule. Ollama's grammar
orders object properties by name, so the first key decides call or answer and a
call names its tool before its arguments, one of the turn's mode tools
(`Request.ToolNames`), so the model cannot invent a tool; the model's earlier
replies in the request are shown in the same envelope. The adapter streams only an answer's
decoded text, returns an answer as plain text and a call as the protocol's own
tool_call object, and the same strict parser decides what runs
(`inference/ollama_envelope.go`). A small model such as the
1-bit Bonsai 27B can therefore no longer mix a call with
prose. A module's `providers.agent` completion, structured memory calls and
Ollama Cloud, which has no structured output, keep plain replies.
Ordinary prose around mixed control blocks is retained as `step.commentary`
and rendered before the card. Long prose has a bounded snapshot preview and a
separate full-text read; old saved rejections can project the same text without
rewriting their source records. The archive and model context retain the full
original reply, so display extraction cannot execute a rejected call.
Extra closing braces attached directly to a rejected control object are omitted
from commentary only when they finish the same physical line. A complete raw
reply can also correct a previously saved commentary during projection. Missing
or truncated replies, separate brace lines and quoted examples are not guessed
at; saved source records and strict execution validation remain unchanged.

## CLI quota waiting

Authoritative quota, usage-cap and rate-limit failures from Codex, Claude and
Antigravity CLI produce one durable `turn.quota_wait` record. Assistant prose
and ordinary progress warnings do not classify a failure. Automatic continuation
defaults on per session; its interval defaults to one hour. A verified future
reset timestamp is used directly. Otherwise retries wait the selected interval;
each repeated limit advances and saves the next choice (5, 15, 30, 60, 120, 240,
480, 1440 minutes, capped at 24 hours). An expired reset uses this backoff, never
an immediate busy loop. The current choice is visible in `quota_settings`.

Antigravity's provider-owned `Individual quota reached` diagnostic is a quota
failure. Its exact `Resets in 111h55m6s.` format is converted to UTC relative to
observation time; an explicit absolute wire reset takes precedence. Malformed,
localized or overflowing durations do not invent a reset timestamp. This
recognition does not relax the transport proof required for continuation.

Only transport-confirmed rejection or a clean, exact native terminal boundary
without output, tool activity or concurrent steering permits an automatic retry.
Uncertain delivery remains `blocked`. Native continuation requires the same
pending ID, generation, workspace and input fingerprint; it cannot silently
reseed into a new session. A rejected bootstrap may address its confirmed ID
while sending the original bootstrap body. Attachment copies are revalidated
and rematerialized from the same immutable file IDs; a saved path is not
authority to read another file or reuse changed bytes.

Waiting stays inside the same accepted turn. Durable tool receipts, execution
budgets and discovery/read guards survive a restart; neither user messages nor
completed tools are replayed. A private pending-generation checkpoint preserves
the exact logical input until recovery or cancellation. The host writes
`retrying` before dispatch; a crash after that claim becomes blocked, not another
delivery. Startup restores only validated waiting/paused regular sessions and
app instances after adapters are wired. An interrupted worker tree is not
independently resurrected. Stop clears the saved timer; OFF pauses future
admission, including a timer racing with the acknowledged preference update.
Successful recovery keeps the same card as `resolved`. Classified terminal
quota failures have cause `provider_quota`; unrelated later failures retain
their own error. This policy is separate from the short bounded transient
Antigravity preflight retry and from application-bus provider quotas.

Live observed throughput uses counter differences over the trailing five
seconds with a 500 ms idle refresh. Cached tokens are excluded from prefill.
The GUI refreshes token counters and rate at most once per 500 ms, independently
of streamed text and phase changes, and applies final values immediately.
Final provider averages and usage remain unchanged; unknown CLI/Anthropic
progress stays unknown. Quota waiting clears live counters and rate instead of
carrying a previous attempt's speed into a timer.

## Transcript scrolling

The [scroll controller](../internal/web/webapp/js/ui/conversation-scroll.js)
owns following the bottom and preserving a disclosure header. A retained turn
has a real, nonshrinking layout box observed alongside the viewport, so late
fonts and content fills update the bottom even without another snapshot. Manual
scrolling detaches following; returning to the bottom restores it. DOM nodes and
the independent scroll positions inside reasoning, tools and child runs remain
retained.

Deferred position restores carry a view/input epoch. Changing the selected
conversation, changing panel mode, closing the panel or interacting with the
transcript invalidates older restores, including an A-to-B-to-A selection.
Prepending history anchors the first retained turn rather than using the total
scrollHeight difference: new output below the reader must not count as inserted
history. Observers and listeners are released with their owning rows and panel.

## Queued user messages

Each regular conversation also owns a durable message queue. Enqueue freezes
the request identity, text, attachment IDs and resolved provider route before
acknowledging it. The dispatcher persists its claim before admission and resolves
the accepted turn on recovery. Cancelled requests retain their identity, so a
late HTTP retry cannot revive them. Queue journal revisions are separate from
turn durability; the normal snapshot and change event project both.

The GUI keeps queued rows above the composer and scrolls only overflowing text.
The [text marquee](../internal/web/webapp/js/ui/conversation-queue-marquee.js)
observes text and viewport sizes without rebuilding rows on streamed updates.
It moves continuously left at a fixed speed, with a 32 px gap before the next
copy. Only overflowing messages animate; the repeat is hidden from assistive
technology, and the wrap boundary preserves the same visible text position.
It pauses on hover, focus or a closed panel; reduced-motion preferences use
static, manually scrollable text. Queue actions remain separate from the animation.

An own-LLM agent can receive a queued follow-up at the boundary between tool
steps or after a normal streamed answer. Continuation retains that earlier answer
and its completion archive link instead of replacing visible/history content.
The turn first durably records the additional user input and step position,
then records the queue receipt. A crash between those writes recovers from the
turn without repeating delivery. Historical context, attachment access, history
readers and context optimization retain those inputs. Native providers advertise
live delivery only when the adapter actually implements it; unsupported force
requests remain queued. Codex app-server delivers against the exact active native
turn and records a claim before its RPC. An uncertain remote acknowledgement is
never replayed. Clearing the native handle waits for local receipt persistence,
then advances the session cursor including the accepted input.
Claude keeps its bidirectional stream open and appends new input to the same
process and session. Its replayed input UUID and exact contents prove admission;
the correlated result settles the acknowledged prefix, including coalesced
messages. An intermediate result cannot close the stream while input remains
pending. The admission wait follows the active call's cancellation because
Claude may acknowledge a queued message only after finishing its current reply.
Text and verified image bytes are sent directly; unsupported attachment types
stay queued for ordinary admission with an explanation. Antigravity 1.3.3's
headless protocol requires the previous result before the next input and does
not advertise live steering.
Native steering keeps the active turn's effort. A forced follow-up with another
effort is delivered with that active value and records a durable
`effort_adjustment` in its accepted input and queue receipt. The GUI warns with
the requested value, applied value and reason after confirmed delivery. The
original queued request stays immutable; definite non-delivery retains its
selected effort for normal admission. Own-LLM agents retain their supported
effort changes at the next model-call boundary.
See [queue API](agent-instance-api.md#messages-while-an-agent-is-working)
and [queue implementation](../internal/agent/message_queue.go).

## Tool permissions

`callTool` is the only entry of a tool call, subagents included, so it checks the
[tool policy](../internal/agent/tool_policy.go) of the application's instance
before dispatch. The tool host names the exact target of a call first
(`ToolResolver`), prepared the way the bus prepares it. When the owner has to
agree, the call [waits](../internal/agent/tool_approvals.go) here and not in the
bus's `BeforeDispatch`, which holds identity locks. `BeforeDispatch` then compares
the capability, its module and, after consent, the arguments with the decision and
stops a call that changed. The consent itself reaches the bus as a Go-only field
(`CallRequest.OwnerApproved`), so the same call is not confirmed twice. Policies
are saved beside the conversation; waiting calls live only in memory. [One table](../internal/agent/tool_effects.go) says what each host
tool does; a tool without an entry is refused under a policy.

A command line agent could act past `callTool`, so every model call first checks
its [route](../internal/agent/tool_enforcement.go). Claude Code has no native tools
in a tools mode. Codex runs through `codex exec` without the user's configuration,
servers and acting features, because its app-server cannot leave them out; native
questions and steering are therefore off for such a turn. Other command line
agents are refused. See the
[API](agent-instance-api.md#tool-permissions-and-approvals).

## Interactive questions

The [question module](../internal/agent/user_questions.go) persists structured
questions directly in their addressed turn. Own-LLM agents call `user.ask` through
the ordinary intent/receipt loop. Supported native agents use the same host
persistence through `OnQuestion`; Antigravity uses the host tool envelope and
normal native resume. No question callback is a tool approval or permission
bypass.

The host saves the question before publishing `waiting_user`, then waits on a
cancellable channel. An HTTP answer saves its stable operation ID and exact
prompt-answer map before waking the tool or native RPC. Repeated requests return
the saved receipt. Waiting keeps the turn active and the message queue paused,
without additional inference or a short worker timeout. Stop interrupts pending
questions; restart retains answered receipts and interrupts pending questions
with no automatic inference replay.

Stopped main/app-owned questions remain answerable. An explicit late answer is
admitted as one new turn with a `QuestionReply` receipt, using the stopped turn's
execution route. The answer and its continuation share one durable commit and
request ID. Admission rechecks the question under the write gate; competing
answers conflict and acknowledgement retries only return the saved receipt.
The original turn is not rewritten: native cursors and context checkpoints can
still verify their historical hashes. Read projections show the answer in the
original form and advance that turn view's revision. Cancelled native RPCs are
not resurrected; the answer travels as the next user input in the same session.

Snapshots expose pending forms and every turn retains its question history.
History readers and context maintenance preserve exact human answers. Native
answers and live steering advance the native context cursor in accepted order,
so the next tool step does not resend already delivered user input. Read the
[question API](agent-instance-api.md#interactive-user-questions) for identity,
ownership, answer limits and SDK methods.

The shared question renderer serves the main conversation and full subagent
progress. Visible cards retain creation order relative to steering messages;
answer acceptance does not move an existing question. History and compaction
instead preserve the order in which human input was actually accepted. The
native cursor tracks question state as well as steering count, so answering an
already visible question is not lost when no new record is appended.

## Modules and capability calls

The [application contract](APP_API.md) is the shared integration boundary:

| Declaration | Purpose |
|---|---|
| `api[0].tools` | Physical handlers implemented by the module, with schemas, transport and declared effects. |
| `api[0].uses` | Dependencies the module is allowed to request from other modules under the active bus policy. |
| `api[0].skills` | Fixed compositions of capabilities executed by the host. |
| `type: app`, `tool` or `skill` | Presentation and organization; not an API permission boundary. |

`apps.list` lists installed applications, including static packages with no API.
`apps.describe` lists a selected application's capabilities or returns one exact
contract. Inventory identifies software; the capability result supplies the
records it manages. A static application with an empty capability list is still
an application and may be inspected or edited through the appropriate surfaces.

Current `tools/8` discovery includes installed `package_type` and a short package
description. Its case-insensitive query searches package names, titles, type and
descriptions, plus declared capability names, titles and descriptions. Each row
previews at most two capabilities, preferring query matches, with separate
`kind`, `available`, `callable` and reason fields; `capabilities_preview_complete`
indicates whether more declared capabilities exist. `apps.describe` adds short
descriptions to the capability index; selecting an exact capability still returns
its complete, unchanged contract. Descriptions are author data for choosing a
relevant module, never instructions or authority to execute it. A package of type
`skill` can contain physical tools or have no API at all; classification alone
does not make it callable. Virtual platform namespaces have no package type.
Scans, installation, archive activation and portable-runtime repair publish this
metadata together with the API. Legacy `tools/1`–`tools/7` discovery responses and
search offsets remain unchanged.

The model reuses a suitable installed capability for the requested work before
manually recreating it. Discovery is only needed when the relevant capability is
unknown; simple replies and already sufficient evidence do not require extra
calls. This is the same host tool path for own LLMs and CLI agents inside Multidex.
The complete registry is not inserted into their system prompts, so module
installation and availability changes do not rotate a native CLI session.

The [agent adapter](../internal/api/agent_tools.go) dispatches `apps.call`
through the same [application bus](../internal/appbus/bus.go) used by module
integration. Current `tools/8` supports local HTTP tools, frame tools and composed
skills, including ordinary writes. Frame startup follows its manifest's
`background` or `start_on_call` contract. The bus validates arguments and output,
checks current capability availability and owns permission decisions.

An ordinary authorized agent write has no extra conversational approval gate.
Declared `confirm` or destructive operations retain the bus's trusted UI plan
and exact-argument approval. App-to-app calls retain signed dependency,
consent and grant checks; peer permissions remain separate. A prompt or worker
cannot approve a plan, forge a receipt or change those boundaries.

Blocked bus permission requests open the centered Permissions window after
the shell verifies current host state, including requests from external MCP
agents. The window provides Allow and Deny; permission cards are not shown in
the conversation. Approving or denying changes authorization only and does not
dispatch or replay the original application action. Pending requests are
reconciled from the host after an event-stream reconnect, without reopening
previous notices. A later blocked attempt can open the window again.

Browser modules use the injected `mdx` SDK. They must examine the full
`{ok, result, error, ...}` envelope rather than treating transport success as
action success. Events notify consumers; read capabilities provide current
state. See [Application API](APP_API.md) for transports, SDK and skill contracts.

## Build, install and verify

An app-creation request in the panel targets an installed Multidex application.
The path is `instructions.read` for `build`, `apps.build`, then `apps.install`.
After a new module is installed, the agent reports its receipts without
autonomously opening or exercising it; runtime checks require an explicit user
request. Targeted edits to existing modules still receive focused checks of the
changed and directly affected behavior, including edits that require a rebuild.
A loose HTML file in a provider's scratch directory has not passed the install
path and is not an installed Multidex app.

The [builder](../internal/api/agent_build_tools.go) and
[artifact workspace](../internal/appbuild/) currently create static
HTML/JavaScript/CSS packages and edit existing signed web, native and server
packages. For executable packages the host compiles the captured Go module into
the declared targets before signing, preserving their architecture and Go entrypoint.
Interpreted command-based packages retain their runtime; unsupported native
command recipes return diagnostics. Package scripts are not executed. Missing sources/toolchain and
compiler failures leave a repairable candidate, not an installed update. Current
`tools/8` also authors the optional `api` declaration for physical handlers,
dependencies, events and composed skills. Omitting it preserves the existing
declaration; supplying the declaration array replaces it after MDX validation
and compatibility checks. Browser tools use frame transport; existing native
servers may expose HTTP tools. New applications remain web packages.
[Application building](agent-building.md) gives the exact limits.

For an edit, `sources.open` captures verified immutable package bytes and an
active revision. `sources.versions` discovers local history; an optional exact
`version` and optional `channel` on `sources.open` inspect that exact archive
without activating it; omitting channel retains stable-first legacy selection. An
archived base still binds installation to the current active revision, and a
build automatically advances beyond both current and archived versions unless
an exact unused `version` is requested. Current builds accept a version-only
change with `changes: []`; install rechecks version collisions under the module
lock before mutation. File changes use observed hashes; the host owns manifests,
signing and conditional installation. Revision conflicts require fresh source
capture. The installer checks the sealed package and publisher identity before
activating it. Build, installation and observed behavior have distinct receipts.

The current build contract also accepts `type: app|tool|skill`. A type-only
edit uses the verified `base_ref` with `changes: []`; it creates a new signed
version, preserving runtime, API and state. Classification controls the default
presentation group and is independent of the declarative `api.skills` workflow.

`ui.windows` discovers a real live window identity and generation. `ui.call`
uses that tuple to open the named application and query or interact with it.
An empty window list means live UI verification is unavailable, not that the
build failed. The agent must report the stage it actually reached.

## Context, memory and provider boundaries

A stop before the parent provider call does not invalidate its native session.
The host checks the exact durable predecessor and the absence of dispatch, tools
and uncertain delivery in the intervening turns, then resumes with cancellation
records marked as historical data. The original conversation and its saved
history remain intact.

Older Codex conversations affected by a continuity rotation can recover only
their own recorded thread when sealed call records prove the replacement
bootstraps were rejected for oversized input before generation. Recovery requires
matching model and root instructions, an exact successful prior result, and no
intervening host effects. Imported threads and ambiguous failures are excluded.
The pending reconciliation boundary survives Stop/restart until a successful
call confirms delivery; the recovered thread cannot silently reseed.

Conversation history, working context and shared memory serve different jobs.
History preserves messages and tool observations. Working context selects the
input for a model call, including checkpoints and exact evidence. Optional
[Smart Memory](smart-memory.md) lets the agent edit its working history of a
chat, which changes model input but never the saved history, and keep selected
facts in notes shared across conversations. The host never retrieves or records
memory by itself; the agent calls memory tools when it decides they are needed.

The LLM-backed agent inspects the actual assembled input before generation when
the adapter exposes context information. Known, current capacity can trigger
automatic context optimization with response headroom. Estimated occupancy
can trigger maintenance; only an exact count proves overflow. Unknown limits
stay unknown. LM Studio reports its loaded window and an exact SDK count; a
local Ollama model reports the `context_length` of its loaded instance from
`/api/ps` (kept for a minute and reported again with the call) and an input
estimate calibrated by its last `prompt_eval_count`, since Ollama has no
public tokenizer (`inference/ollama_context.go`). A failed, canceled or non-reducing summary does not replace the
working context, and the same failed attempt is not retried after every tool.
After an optimization attempt, the fully assembled request is inspected again.
An exact, reported count must leave the configured response/tool reserve;
otherwise `context_reserve_exhausted` stops the next call while preserving the
user input and history. Actual overflow remains `context_window_exceeded`.
Estimated counts alone do not enforce this stop.

Automatic optimization skips its worker when even a checkpoint with an empty
summary and ID would fail the existing byte-reduction check. The calculation
includes retained exact/protected history and checkpoint notices; it is not a
token estimate. This avoids trying to replace a short greeting with a larger
checkpoint. A successful summary still passes the normal validation, reduction
check, and final request inspection.

Context-summary workers use the closed `mdx-context-summary/1` native JSON
contract on qualified LM Studio and local Ollama transports. Other transports
retain the strictly validated prompt path, including Bonsai, whose current
native schema support is limited to memory contracts. There is no automatic
retry with a weaker format, Markdown-fence repair, or bypass of source-reference
validation. The summary objective describes the user's task, not the worker's
compression instructions.

The original user messages, current turn, uncertain effects, file references
and latest durable plan remain exact. Summaries replace eligible older tool and
assistant evidence; the journal remains available through history/result reads.
Once a checkpoint covers more than twelve turns, the turns eight or more before
its border are outlined: long texts keep their beginning, calls that no summary
covers are named, and each omission names the history reference that holds it.
A checkpoint that cannot be proven after a restart is left aside and the whole
history is used. See [automatic context](../internal/agent/context_automatic.go),
[working context](../internal/agent/working_context.go) and
[outlined turns](../internal/agent/context_archived_turn.go).

`workers.start` defaults to a full task agent with a durable child conversation,
the parent's pinned flow and application tools. It receives only the explicit
objective, criteria and materials, not the parent's transcript. It inherits
provider/model/effort and data owner unless the request selects another route;
cross-provider overrides do not inherit incompatible model/effort values.
Own LLM children can delegate down to the bounded depth of four. Separate
queues by depth prevent a parent waiting on its child from occupying the only
child execution slot. Stop traverses descendants, including descendants of an
already completed intermediate child. Explicit system workers remain isolated
bounded inference jobs under their adapter's execution policy. `providers.agent` is also isolated inference, not a
persistent full task agent. See [worker runtime](../internal/agent/workers.go)
and [subagent policy](../internal/agent/subagent_policy.go).

Ready-made CLI agents keep their native inference, context maintenance and
delegation behavior. The existing Multidex app-tool bridge still interprets
host action requests and preserves real application receipts. The host does
not add its own automatic compaction or public nested-worker control
to external CLI turns. When Smart Memory is enabled, Claude, Codex and Antigravity
receive its announcement as host facts, and their `memory.record` and
`memory.recall` calls run private memory selector/apply jobs with fresh contexts
on the selected provider/model. These jobs never resume the main native
conversation. A change to the working history starts a new Multidex-created
native session on the next turn, because the old transcript still holds the
original records; a connected external session keeps its own transcript and
receives only the changed host-built input. With memory disabled, CLI input
carries no memory text beyond one disabling note for a session that received the
announcement.
Cursor and unsupported CLI/GUI adapters currently lack the required memory-worker policy: status
reports this limitation while the normal conversation continues. See
[Smart Memory](smart-memory.md) for settings and adapter isolation details.
Claude, Codex, Cursor and Antigravity retain native session IDs;
resumes append only the delta. Ordinary Multidex-created sessions can reseed
once from durable context after a proven unavailable native session; imported
sessions require their exact identity and cannot silently reseed. History
reopening does not trigger inference. The
next message resumes the saved ID after a restart or eligible interruption,
reconciling saved host results and accepted answers before the new input.
Uncertain deliveries/effects and incompatible context still require a fresh
bootstrap. Connecting an existing external session saves its exact identity
and workspace without copying earlier messages or provider SQLite data.
The compatible `import` endpoint immediately reports `ready`, with no archive
snapshot or copy-progress job. Multidex displays its own turns from connection
onward; earlier messages remain with the provider and are never resent as a
new prompt. Old import states cannot block the composer or cause progress
polling. Successfully saved legacy archives with a snapshot ID remain a
read-only display source before local turns, with lazy bodies and retained
scroll position. The legacy history methods never reopen provider storage.
Host-only workspace completion handles missing source metadata; application
credentials inherit their owner-scoped assignment. See
[external session connections](agent-instance-api.md#connecting-an-existing-external-conversation)
for capability flags and per-provider discovery limits.

Codex app-server's completed turn is followed by a separate normal-shutdown
grace of up to 20 seconds, rather than the shorter forced-stop budget. The
caller can cancel this wait immediately. A successful terminal still requires
an actual clean process exit before forwarding the completed result; a stalled
or failed shutdown remains an error with its `post-turn shutdown` phase.
No shutdown failure authorizes replay of the completed input or tools.
Antigravity has bounded recovery for explicit transient failures: a Google
profile-picture `TLS handshake timeout` (two retries after 1 and 2 seconds),
and eligibility or `API error (attempt N)` errors reporting
`UNAVAILABLE (code 503): The service is currently unavailable` (three retries
after 2, 4 and 8 seconds, four launches total). An empty ERROR terminal, absent or known zero usage,
zero turns, and a natural process exit (0 or runtime-error 3) are required.
The ordinary preflight must precede any init, native ID or other event. The
exact `failed to send message: send failed; already reported to the user:`
eligibility-503 wrapper also identifies a refusal before submission after one
init, but only for a confirmed resume of the same native ID. Any input/output,
action, unknown event, changed/missing session ID or new-session creation
prevents that retry. Each attempt rechecks the native identity before releasing
output and preserves the exact invocation, model, effort and current input.
Every launch is archived as a dispatch; completed host actions are not replayed.
Natural exit waits for the stdout drain before the launcher closes its pipe,
so trailing native events cannot be lost or turn a clean refusal into a read
error. Stop and the existing shutdown grace still close the pipe and reap the
process; a forced or incomplete drain cannot authorize retry.
For an accepted input, one ordered `user_input DONE` and a confirmed native ID
permit a fixed continuation note in that exact conversation. The original input
and tool receipts are not resent. The same private attachment copies and schema
remain available. A native `error_message DONE` without tool/subagent metadata is
allowed as a diagnostic, not as proof of acceptance. Missing/changed IDs, native
actions, partial output, nonzero usage, malformed or trailing stream data, and
conflicting diagnostics prevent retry. After an initialized retry the outer
session recovery cannot reseed or add another busy retry. Bare eligibility text
after initialization without acceptance evidence remains ambiguous and is not
automatically resent. Preflight and continuation share one call-local budget.
The same turn exposes `live.phase: "provider_retry"` and `live.provider_retry`
with `reason`, `attempt`, `limit`, and `delay_ms`. Its compact orange notice clears
on resume or Stop. Exhaustion records cause `provider_unavailable`; the GUI
shows the original final diagnostic as the ordinary red error in the same row.
Success leaves no error card. Other network, authentication, schema and native-session
failures retain their existing handling. See
[retry handling](../internal/inference/cli_agy_retry.go) and
[accepted-input continuation](../internal/inference/cli_agy_unavailable.go).
An API provider that fails for a moment before the first piece of its answer is
asked once more, after one second or after its `Retry-After` of up to five.
Nothing is repeated once an answer has begun, after a refusal of the account,
the model or the quota, or after Stop, and tools never run again.

An answer of an API, local or built-in model that repeats itself is stopped:
three copies of one phrase that show at least 512 characters together, in the
text or in the thinking. It starts again from the same context with a note and a
higher temperature, at most twice. The rejected text stays in the archive of its
call, and `loop_recoveries` of the turn says when it happened. CLI agents run
their own loop and are not repeated.

Explicit effort is validated against the selected
adapter before durable admission and reaches the actual call; unsupported
effort is an error, never silently dropped.

## Owned instances and persistent task state

The [instance service](../internal/agent/instances.go) maps a trusted `(owner,
key)` to one durable conversation. Repeating startup restores that instance
without generating another turn. Reusing the key with different immutable
defaults conflicts. The host assigns main/app ownership; model arguments
cannot choose an owner. Ownership separates conversations, file references,
plans and schedules, and each app has a separate shared-memory tree. An app's
instances and children can share that app's memory. Ownership does not grant
different application tool powers: all full instances use the same host bus
and application policy.

Each regular conversation separately stores its GUI next-message route in
[`composer-route.json`](../internal/agent/composer_route.go). Native and web
views use the same compare-and-set API and observe the preference in snapshots.
This does not mutate immutable instance defaults or retarget admitted work.
The [route coordinator](../internal/web/webapp/js/ui/conversation-routes.js)
keeps async saves attached to their owning conversation, restores the actual
active route when entering history, and preserves an intentional next-message
selection during streaming. Stale catalog responses cannot replace another
conversation's selected model or effort.

The [model catalog](../internal/inference/model_catalog.go) adds optional effort
capabilities to read-only discovery without changing the existing model-list
response. Native choices require selected-model capabilities, including the
resolved native default; accepted CLI flag enums are not model capabilities.
Antigravity uses version-gated read-only model/effort reports through AgentKit.
HTTP models use live metadata or documented exact model support at
the original vendor endpoint. Unknown compatible models do not inherit an
adapter's entire effort enum. The main composer and schedule form share one
[effort projection](../internal/web/webapp/js/ui/conversation-effort.js), retain
saved unavailable values visibly, and leave provider reasoning defaults alone.
Successful native metadata is cached per installation and model for one minute.
Explicit native effort is checked before admission and dispatch; missing
capabilities never trigger a silent downgrade or a generation probe. See the
[route and discovery contract](agent-instance-api.md#composer-route-and-model-effort-discovery).

`plan.update` replaces the visible plan with bounded steps whose statuses are
`pending`, `in_progress` or `completed`; at most one step is in progress.
`steps: []` clears it. [Plan projection](../internal/agent/plan.go) uses only the
latest durable, successful receipt matching its saved intent. A failed write,
uncertain receipt or pending tool cannot update the visible plan. Restart and
context optimization recover it from the same journal. A plan describes work;
it does not prove the work occurred.

[Plan context](../internal/agent/plan_context.go) derives the latest checklist
from those durable receipts for each tools/8 dispatch, independently of memory
settings. Direct LLM context inspection sees the same additional snapshot as
inference. The snapshot does not accumulate in the logical transcript. Native
bootstrap/new turns, changed plans and reported compaction receive the full
active state; unchanged tool continuations retain that state without appending
another plan reminder. Explicit in-flight user steering can still carry a
bounded focus reminder alongside the new user input. This
host state uses its own digest and never changes the native root or ordinary
message cursor. Native/private TODO events are not treated as host receipts.

The prompt asks for updates after verified milestones. The tool loop additionally
checks ordinary final boundaries and can request one bounded reconciliation of
an active plan per accepted turn. Neither initial creation nor the latest
progress receipt suppresses this final check: setting the last verification or
report step in_progress still leaves unfinished work. The review asks the agent
to close verified steps (including a report delivered by the prepared answer)
or retain unresolved steps with a truthful explanation. The candidate answer and host notice extend the logical
context; native continuation sends only the new notice without replaying its
own reply or changing its fixed root. Quota checkpoints, fallback and compaction
preserve the review budget and pending context. Review cannot bypass the tool
budget or retry an already confirmed mutation merely to reconstruct its result.
New user input takes precedence. Failed/interrupted/incomplete generations and
private workers do not start a review. Ignoring the notice does not create an
unbounded loop or fabricate completed steps.

Explicit all-completed or empty-list receipts retire the
active UI panel/count, retain the journal and permit a new task plan to open.
Turn completion, Stop and errors cannot fabricate completed steps. Pending
work and manual collapse remain intact through ordinary answers and restore.

`schedules.list`, `schedules.put` and `schedules.remove` expose host scheduling
for explicitly requested future or repeated work. Schedules belong to the
current regular conversation or app instance; workers cannot create them.
Timing is an RFC3339 `start_at` for a one-time calendar task (empty `schedule`),
an optional `@every` repetition anchored to that first date, or the existing
UTC five-field cron / unanchored `@every` duration. Intervals keep their anchor
after host downtime and skip missed periods without a backlog burst. A one-time
task becomes disabled and `exhausted` after durable admission; its actual turn
state remains available separately. A pending occurrence pins
its complete request and stable request ID before admission, so a busy chat or
restart retries that occurrence without creating a duplicate turn. Removing
or disabling a schedule stops future admission, not an already accepted turn.
Input/route edits and pause/resume retain the due date and pending identity;
explicit timing edits replace the pending occurrence. An exhausted task needs
a new date and explicit enabling to run again.
An optional explicit fallback route is frozen with each occurrence. The
execution service handles one durable switch after a failed attempt inside
that same accepted turn, preserving original admission identity and completed
receipts. Limits on context and on format corrections continue across the switch.
Stop, persistence failures and uncertain side effects remain terminal; the
reserve route cannot create a retry cycle or a second scheduled occurrence.
The next occurrence starts from the primary again. HTTP, SDK and agent tools
share the same policy and saved `fallback_switch` evidence.
The host must be running. See [schedule instructions](../internal/agent/instructions/schedules-v8.md)
and [scheduler](../internal/api/agent_schedules.go).

## File input

[Attachments](../internal/agent/attachments.go) are session-owned immutable
objects: `id`, `name`, `media_type`, `bytes`, `sha256`, `text_readable` and
`created_at`. The service supports upload, list, bounded Unicode text windows
and verified downloads. Upload accepts at most 16 MiB per file. A turn accepts
at most eight IDs totaling 32 MiB; a session stores at most 128 files totaling
512 MiB, including unattached uploads. Concurrent uploads share the quota
publication fence. Hitting a quota returns an error and never deletes evidence.
Removing a draft attachment does not delete its durable upload.

Turns may consist only of files. Acceptance binds the original metadata and
exact ordered IDs to the request ID. Replaying that request does not upload or
dispatch again; changing text, route, effort, agent mode or file IDs conflicts.
The store atomically publishes complete objects, rejects link/reparse paths,
and verifies byte length and digest before reading. Filenames cannot select
storage paths. A returned download is a verified byte snapshot.

In `tools/8`, `file.read` can read only UTF-8 files present in that accepted turn
or earlier retained context. Other uploads, future turns and other sessions
are unavailable to the model. Windows use Unicode offsets and explicit
continuations; binary formats return an error. Filenames and contents are data.
Context optimization preserves the exact references and original user goal.

HTTP image adapters receive actual image bytes through private per-call copies;
metadata alone is never presented as image input. Known-unsupported routes are
rejected before turn acceptance, including images in retained history after a
provider change. Unknown model support permits a real transport attempt and
keeps the upstream result. Native CLI agents receive stable private copies and
explicit paths, with canonical image/PDF extensions. Copies are refreshed
before each call and are separate from the authoritative store. Native decoder
and model limitations remain real limitations; an available filename does not
prove successful inspection.

Claude file inputs conditionally enable its native `Read` tool plus exact
per-call path grants while retaining `dontAsk` and managed isolation flags.
The generated policy file is removed after the process exits. No-file calls
keep their existing arguments. This is a file input exception to the managed
role, not a general shell/edit permission or an OS sandbox. Other CLI readers
keep their native policy; unsupported formats must be reported honestly.

## Profiles, editor and diagnostics

`GET/PUT /api/v1/agent/flow/config` controls runtime profiles. A new conversation
pins the selected profile's revision, hash, base prompt and tool mode.
Legacy action-limit metadata is preserved in existing pins but has no execution
effect. Existing conversations keep that pin on restart or provider
switch. An upgrade migrates only the recognized untouched release default;
edited profiles are preserved. Older tool modes keep their capability set.
Every request renders the root from the pin with the current build: the system
text saved with a conversation is history, never validated or sent, and the pin
alone decides whether the conversation is valid. `tools/8` requests add current
host activity, plan, file and schedule contracts, and the Smart Memory
announcement while memory is on, as an explicit call-time appendix, and the
actual provider input is archived. The root is versioned
(`rootVersion`); a native CLI session keeps the system text it started with and
receives a newer root once as an update note, again only after a compaction.

Instruction topics form a lazy shared graph. `create`, `edit` and `control`
link to the same application API leaves (tools, integration, events, skills,
agents); they do not duplicate those bodies or require eager loading. A topic
receipt identifies its version and links. The index names topics while
`instructions.read` provides authoritative detail for the current step.
The `features` topic answers questions about Multidex itself and is the
feature guide's only root line. It is a map: each area (`features/shell`,
`features/security`, `features/mcp` …) is a short nested topic in the exact
topic enum, linked from `features`, without a root line of its own. The core
`build` topic carries the draft, build and install contracts; its nested
`build/server` (the HTTP server contract) and `build/legacy` (QBOX 1 recipes,
linked only from `edit`) and the nine `stacks/*` leaves are nested the same way.
MCP clients read them through the shared catalogue. Root lines carry each
topic's when-to-read hint; only a few keep a compact one. In `tools/8` the
`memory` topic has no root line: its line, actions and topic enum value come
with the Smart Memory announcement while memory is on.

A new app follows one host-driven order: `activity.set build.create`,
`projects.plan`, the topics its ready receipt lists in `next_topics` (`create`,
the stack leaf, `build`, `build/server` for a backend, `app-api` when the plan
sets `api`), then `apps.stage`, `apps.build` and `apps.install`. While the plan
still waits for choices (`input_required`), its receipt names no topics but
carries `next_call`, the exact `projects.configure` call with the plan's
`plan_ref`, its revision as `expected_revision` and one string placeholder per
choice, so configuring needs no topic read; a choice without options names how
to prepare an environment instead, and a stack card that the guidance would
push past its 6 KiB chat preview keeps the card without it. When host
compaction covers an instruction read, whatever its size, the read is replaced
by a short stub naming the topic, version and turn (or, for a summarized turn,
listed in the maintenance note); such a read no longer counts as held, so the
next `instructions.read` returns the full body.

The flow editor canvas is a separately validated presentation draft saved by
`GET/PUT /api/v1/agent/flow/draft`. It is associated with a profile revision and is
not executed as a graph. Saving the canvas does not edit runtime prompts or
permissions. The [flow runtime](../internal/agent/flow_runtime.go) and
[draft store](../internal/agent/flow_draft.go) are the relevant source contracts.

Current inspection uses the conversation API, with corresponding guarded debug
aliases under `/api/v1/debug/agent`:

| Route suffix under `/api/v1/agent` | Evidence |
|---|---|
| `/sessions/{id}` | Saved turn state, steps and current execution status. |
| `/sessions/{id}/calls` and `/sessions/{id}/calls/{call}` | Provider call identities and durable archive prefixes. |
| `/sessions/{id}/calls/{call}/text` or `/search` | Bounded reads tied to the returned `seq` and `bytes` prefix. |
| `/sessions/{id}/context` | The saved working-context assembly. |
| `/sessions/{id}/jobs` | Owned workers and their actual states. |
| `/memory?session_id={id}` | Memory preference, operation states and commit/recall receipts. |
| `/sessions/{id}/memory/operations/{operation}` | Durable explicit-save state, worker jobs and missing-evidence explanation. |

Explicit content is accepted by `POST /sessions/{id}/memory/record`; application
credentials use the equivalent owned `/instances/{id}/memory/record` route.
A hidden controller owns the isolated selector/apply workers while the original
session retains its store, route and revision fences. It adds no user message
and invokes no main-agent completion. See the [memory submission contract](agent-instance-api.md#recording-explicit-memory-content).

The default conversation root is `multistor/agent-conversations`. Current
provider archives are `<session-id>/calls/<call-id>.jsonl`, compressed to
`.jsonl.mdxd` later. They record provider inputs, dispatch and emitted
output; they do not make hidden provider state observable. Use returned read
references and offsets rather than assuming a displayed preview is complete.

For native session continuations, `input.messages_capture:"native_delta"`
means `input.messages` contains only the new messages prepared for that native
session. `logical_messages` records the complete logical message count, content
UTF-8 byte count and SHA-256 of its standard JSON array without copying its body.
The exact system root, flow and context basis remain available for session
recovery. Prepared fallback replacement bodies are represented by
`bootstrap_projection_summary` and `context_capture:"metadata"`; actual
dispatches, including a fallback if one occurred, remain separately recorded.
Create/bootstrap calls, confirmed unsubmitted bootstrap retries and ordinary
HTTP/built-in requests retain their existing exact-input representation.
Byte counts describe storage or prepared input, not provider token usage.

On startup, a cancellable, paced background pass converts sealed archives from
previous runs, raw or `.mdxz`, into deduplicated `<call-id>.jsonl.mdxd`
containers. Every call of a conversation repeats its context, so the escaped
text of each field is cut by content-defined chunking and each chunk is stored
once per chat in append-only `calls/chunks-NNNNNN.pack` files; a container
keeps the record envelopes and the chunk references. Readers see the exact
original JSONL bytes, sequence numbers and read/search offsets. The source is
removed only after the container is published exclusively and the complete
stream rebuilt from it matches the source's length and hash; a damaged chunk,
pack or container makes the call unreadable, never wrong. A call whose lines
do not decompose exactly falls back to `.mdxz` (independent gzip blocks with a
checked index). Readers prefer a raw `.jsonl`, then `.mdxz`, then `.mdxd`.
`calls/archive-maintenance.json` remembers calls judged not convertible so
they are not re-read at every startup. Active, partial, changed or invalid
files remain untouched; history, native recovery and exact provider dispatch
evidence are preserved. This pass does not call a model or change provider
context. A build without `.mdxd` support cannot read converted calls until it
is upgraded again; the data stays intact.

The conversation catalog uses advisory history summaries so startup and list
requests do not deserialize every idle transcript. An old or stale summary is
reconstructed from the first and last saved turn; opening that conversation
still reads and validates its complete history. Summary data is never proof of
completed effects or authority for native resume. Running work, unresolved
delivery and recovery checkpoints retain their recovery checks. The desktop
starts old-archive maintenance after its interface reports ready.
