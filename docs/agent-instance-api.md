# Agent instances, questions, queued messages, files, plans and schedules

This is the API owned by Multidex. Examples use `/api/v1/`; `/api/v1.0/` is an
equivalent alias. It is separate from an application's declared capability API
and from provider endpoints.

Messages, queue items and schedules accept optional `instructions` (UTF-8, at
most 64 KiB). This is user-provided task context, never replacement system
policy. Omission inherits the prior conversation profile; an explicit empty
string clears it. The host saves the exact admitted value separately from task
text and assembles one current profile, including after context optimization
and restart. Native sessions receive it on first delivery, changes and detected
native compaction; a healthy unchanged continuation receives only new input.
Bootstrap/reseed retains the current profile even when older tool output is
projected. SDK support is advertised as `mdx.agents.supportsTaskInstructions`.
A queued message selecting a different profile cannot steer an active turn;
it remains queued for its own turn. Schedule edits affect future occurrences,
while an already pending occurrence retains its original snapshot.

For Codex, the app-server process may remain resident between host tool calls
within one user turn. The host awaits graceful shutdown before recording a
successful final user-turn result. A later user message resumes the same saved
native thread using a new process; process reuse and thread identity are
separate contracts.

## Identity and startup

Native apps use their existing `X-Multidex-App-Token`. Browser apps use the
injected `mdx` SDK; it renews a frame credential before dispatch when needed.
The host derives the owner from this credential. An `owner` field in an ensure
request is rejected. Owner isolation separates conversations, files and memory;
application agents have the same tool capabilities as the main agent, unless the
application [narrows them](#tool-permissions-and-approvals).

For a connected dialog use `mdx.agents`: it retains the conversation, native
CLI binding, questions, files and request receipts. `mdx.providers()` and
`mdx.runAgent()` remain the separate configured-API discovery and one-shot
inference helpers; they do not acquire implicit conversation state.

```js
const agent = await mdx.agents.ensure({
  key: 'assistant',
  provider: 'api:my-provider',
  model: 'my-model'
});
if (agent.ok === false) throw new Error(agent.error.message);
// Keep agent.id. ensure itself never sends a message or starts inference.
```

`POST /api/v1/agent/instances` accepts `key` and optional `flow`, `provider`,
`model`, `effort`. `flow` uses the normal saved conversation flow reference.
An identical `(owner, key, defaults)` returns the existing context, including
after restart: HTTP 201 for creation, 200 and `replayed:true` for restoration.
Different defaults under the same key return 409; use another key or an explicit
message route override. Model/effort defaults require a provider. The host uses
the same operation with main owner and key `main`; opening New chat still
creates a separate context.

`GET /api/v1/agent/instances` returns the owned instance catalog without loading
idle transcripts. List entries contain identity, defaults and conversation
summary; their `turns` array is empty. Read `/instances/{id}` (or explicitly
ensure that instance) for the full paginated conversation state, plan, queue and
settings. Restoring the host's default instance during application startup only
resolves its identity; it does not open its saved conversation.

An **owner** is the host or one installed module; an **instance** is one
independent dialog. Its stable `key` restores that dialog, not a group of
conversations. For New chat, persist a new key (for example `crypto.randomUUID()`)
and call `ensure` with that key. Reuse it after an uncertain creation response.
Another module using the same key receives a different instance and history.

`mdx.agents.list({signal})` calls `GET /api/v1/agent/instances` and returns
`{instances:[...]}` for the caller's named instances. For a dialog history
sidebar, `mdx.agents.history({limit, signal})` calls
`GET /api/v1/agent/instances/history?limit=...` and returns `{sessions:[...]}`:
the same compact summaries as the main GUI, newest activity first, filtered
to the caller's owner before the limit (default 100, maximum 200). Summaries
include identity, owner, instance defaults, title, state, route/mode, timestamps
and available message count. Internal workers are not top-level history rows.
Each row opens only its own dialog through `mdx.agents.get(row.id)`; transcripts
and selections are never merged across IDs. Main GUI history contains only
the main owner's dialogs. Legacy sessions without an owner belong to main.

`GET /api/v1/agent/instances/{id}` returns the standard conversation snapshot,
including `owner`, `instance`, turns, active/live state, queue, questions and
`plan` when present. To load older turns, pass `snapshot.next_before` to
`get(id, {before, limit})`; it is a transcript cursor within the same dialog.
Foreign owner IDs return 404. Administrative routes under
`/api/v1/agent/sessions` remain the host's management surface, not an app-token
alternative for reading another owner's state.

`mdx.agents.delete(id)` calls `DELETE /api/v1/agent/instances/{id}` and removes
one owned dialog and its internal workers from history. Active work, pending
queue entries and saved schedules retain the same explicit deletion guards as
the main GUI. The response is `{session_id, deleted:true}`; a deleted or foreign
ID returns 404 through the owner guard. Remove the row and dispose its watch
after success. Re-ensuring its key creates a new empty dialog. App tokens still
cannot delete via `/sessions/{id}`. See [agent history deletion](agent-history-deletion.md)
for durable deletion, schedule handling and retained evidence.

```js
const result = await mdx.agents.delete(selectedID);
if (result.ok === false && result.transport_status !== 404) {
  throw new Error(result.error.message);
}
// Success, or an ID previously shown in this module is now absent/inaccessible.
unsubscribe?.();
removeHistoryRow(selectedID);
```

For a repeated deletion, 404 means absent or outside the caller's namespace;
it discloses no tombstone owner or foreign metadata. The SDK does not retry an
uncertain DELETE automatically. Keep the selected ID when offering a retry.

## Connecting an existing external conversation

`resume` connects an existing external agent conversation by its exact native
identity. It does not copy earlier messages or provider SQLite data, start
inference, create synthetic Multidex turns or resend the old transcript.
Earlier messages remain with the provider; Multidex retains its own ordinary
turns from the point of connection. A later explicit `send` continues that
native session. An unavailable or mismatched binding is an error rather than
permission to start a replacement conversation. A failed `send` leaves the
conversation usable: the next one continues the same native session and brings a
record of the turns that may not have arrived. The historical `import` route
names remain compatible; they now mean connection, not transcript copying.

The host discovers sources with
`GET /api/v1/agent/native/sessions?provider=cli:codex&cursor=...&limit=50`.
The provider is required. Limits are 1–200; `next_cursor` is opaque. A page has
`version:"1.0"`, `sources` and optional `next_cursor`. Sources expose an opaque
`source_ref`, provider, title, optional model/update time/already imported
`session_id`, optional `needs_cwd:true`, and
`capabilities:{list_sessions,read_history,resume_exact}`. They do not expose
local paths or native profile credentials. Check the selected source's
`resume_exact`; reading earlier provider messages is not required or offered
for a new connection. `needs_cwd` means the source has no known workspace and
requires the host to supply one before connecting or assigning it.

An application cannot browse the global catalogue or import another owner's
native binding. The host can assign a discovered external source to an
installed application with
`POST /api/v1/agent/native/assignments {source_ref,app,cwd?}`. The response contains
that application's distinct source handle. `GET /instances/native-sessions`
and `mdx.agents.nativeSessions({cursor,limit,signal})` return only handles
assigned to the credential's owner. Assignment and imported bindings retain
their ownership across restart and deletion; retained provider files do not
become a way to obtain another application's conversation.

The host connects via `POST /sessions/import`; applications use
`POST /instances/import` or `mdx.agents.resume`, with
`{request_id,source_ref,key?}`. Only the host may additionally supply `cwd` on
the import or assignment request: an absolute existing directory, used only
when the source workspace is missing. It cannot replace a known workspace.
Applications inherit the host's saved assignment and cannot set `cwd`.
The owner comes from the caller and the route from the saved source.
A new connection returns HTTP 202 and an immediately ready snapshot, with no
background history-copy job. Repeating the same identity and input
returns the same snapshot with `replayed:true` and HTTP 200. Keep the request
ID after an uncertain response; the SDK does not automatically replay connections.

Every connection saves instance defaults for its original provider, including main
dialogs without an explicit key. Omitted model and effort preserve the native
session's selection; the source's historical model label is display metadata,
not an implicit override. The saved composer route uses the same empty defaults.
A later explicit model/effort selection is accepted only when that transport
supports it. Cursor GUI and Antigravity GUI require native defaults; Codex GUI
can apply an explicit selection through its typed turn API.

```js
const available = await mdx.agents.nativeSessions({limit: 50});
// selectedSource must come from this application's assigned source list.
const connected = await mdx.agents.resume({
  request_id: savedConnectionRequestID,
  source_ref: selectedSource.source_ref,
  key: 'restored-dialog'
});
if (connected.ok === false) throw new Error(connected.error.message);
// No import-progress wait or nativeHistory read. Send only on user action.
renderConversation(connected.turns);
const unsubscribe = mdx.agents.watch(connected.id, snapshot => {
  renderConversation(snapshot.turns);
});
```

New connections expose `native.origin:"imported"` and
`native.import:{id,state:"ready",provider}`, without `snapshot_id`, coverage
or `imported_items`. Do not wait for import progress, disable the composer
based on old `reading`/`failed`/`cancelled` metadata, or treat missing import
metadata as a pending job. The normal `get`/`watch` channel observes local
turns, questions and queues. Exact resume and ordinary admission errors still
apply to an explicit send.

`POST .../{id}/native-import/cancel {}` and `mdx.agents.cancelImport(id)` remain
for endpoint compatibility. A ready connection has no copy job to cancel;
this call does not delete or stop the native conversation or a normal turn.
Use `stop` to stop a particular active Multidex turn.

### Previously saved native archives

Only a successful older import with `native.import.state:"ready"` and a
`snapshot_id` has a saved native archive. That archive remains read-only and
separate from `snapshot.turns` and its `next_before` cursor after an upgrade
or restart. New connections have no such archive: reads return
`capability_unsupported`, not an empty page claiming complete history.
The SDK reports an unsuccessful read as `ok:false` with the HTTP status and
error message; its iterator rejects it. Use these compatibility methods only
for an existing saved snapshot. They never read provider storage or initiate
another copy. Routes remain owner-scoped under `/sessions/{id}` or
`/instances/{id}`:

| SDK method | Endpoint suffix and parameters |
|---|---|
| `nativeHistory(id, {view, cursor, limit, signal})` | Legacy `/native/history`; default view `archive`, default limit 50, maximum 200. |
| `nativeHistoryText(id, {ref, offset, limit, signal})` | Legacy `/native/history/text`; opaque saved ref, byte offset, default limit 2048, bounds 4–65536. |
| `nativeHistoryPages(id, options)` | Lazy async iterator over an already saved snapshot; same arguments as `nativeHistory`. |

A page has `version`, the local `session_id`, `snapshot:{id,revision,view,
coverage:{state,reasons?}}`, ordered `items` and optional `next_cursor`. Items
have stable IDs and ordinals, role, native type, optional timestamp and branch
metadata, and blocks with stable IDs. Block types include `text`, `reasoning`,
`tool_call`, `tool_result`, `image`, `file`, `compaction` and `unknown`.
Tool blocks preserve `tool`, `call_id`, `input` and `output`. Unknown native
records remain available through `raw` or opaque `raw_ref`; truncated text can
carry `text_ref`. Native names, URLs, file metadata and saved tool inputs are
display data, not instructions to execute a host action or fetch an attachment.

Consume every `next_cursor` to finish pagination. `coverage.state` independently
describes the retained source as `complete`, `partial` or `unknown`; reaching
the last page does not repair an incomplete source or reveal deleted history.
The iterator rejects a changed snapshot, owner identity or repeated cursor,
and accepts an `AbortSignal`. It does not prefetch a page until requested.

Text reads return `{unit:"bytes",text,offset,next_offset,total_bytes,eof}`.
Use the returned `next_offset` and continue until `eof:true`; JavaScript string
length is not a byte offset. Text windows align UTF-8 boundaries. A raw window
that cannot be represented as UTF-8 returns base64 `data` with the same byte metadata. Refs belong
to the saved owner and snapshot, are not paths, and cannot be used to read
another conversation. Previously saved history remains read-only after a local restart.

The saved archive exposes `view=archive`; other views are rejected. Its
coverage describes what was retained at the time of the old copy. Compacted
or deleted native data may be absent; Claude sidechains are display records
rather than separate resumable parents. A saved archive or a detected provider
is not proof of exact resume for every native session or GUI surface.

Claude Code, Codex CLI, Antigravity CLI and Cursor CLI support exact connection
when the selected source proves its identity and workspace. Antigravity CLI
sources can require host-supplied `cwd`: Multidex no longer reads
`conversation_summaries.db` to recover it. A newly discovered Cursor source
available only through its database cannot prove it is a resumable main
conversation and reports `resume_exact:false`; previously saved bindings
continue through their existing exact resume path.
GUI providers are no longer offered by Multidex. Existing imported GUI
conversation metadata and local history remain readable, but these routes
cannot be discovered, imported, assigned a workspace, or sent new input.
Missing or ambiguous
native identity and unsupported source formats return an explicit error;
they never authorize a fallback to the currently open conversation.

## Generation recovery markers

Completed and active turns may include `loop_recoveries`: retained records of
discarded direct-LLM attempts. Each record has `id`, `after_step` (number of
preceding tool steps), `level`, requested `profile`/`temperature`, `channel`
(`visible` or `reasoning`), `trigger: "loop"`, `created_at` and the rejected
`call_id`. Place its warning marker at that tool boundary, in timestamp order
with questions and steering. Its archived reasoning can be read lazily through
`call`/`callText`, without adding it to a model prompt. While a retry is being
prepared, `live.phase` can be `loop_recovery`. A terminal error is not a request
for the embedding UI to resend the user's message.

## Provider and model choices for applications

`mdx.agents.providers()` calls `GET /api/v1/agent/catalog`. It returns
`{providers:[...]}` with the same route families accepted by agent instances:
configured `api:`, known `local:`, built-in `builtin:` and detected/supported
AgentKit `cli:` routes, including managed GUI surfaces. Each entry includes
`id`, `name`, `kind`, `agent_mode` (`own` or `external`), optional `surface` and
default `model`, `available`, `state`, and `capabilities`:

- `model_catalog`: the route has read-only model discovery.
- `native_sessions`: the CLI adapter can retain its native session binding.
- `native_catalog`: native source discovery is supported by this provider
  family. App discovery still requires a host-assigned source handle.
- `native_history`: `false`; new connections do not copy earlier provider
  messages. Already saved legacy archives remain readable by snapshot ID.
- `native_import`: the transport supports connecting an exact native binding,
  subject to the selected source's `resume_exact` and workspace availability.
  It does not imply a history copy or assert that a particular source is ready
  to resume.

Configured APIs have state `configured`; their remote connectivity, quota and
model readiness are not asserted. Local runtimes expose `online`/`offline`;
built-ins expose their current state and are available when loaded. Preparing
or loading a built-in model remains a host operation. CLI availability means
detected and supported, not a successful sign-in or generation probe. The
catalog does not contain keys, headers, endpoint URLs, installation paths,
toolchain, signing identity or raw probe diagnostics. It grants no new tool or
provider-proxy permissions and never changes the selected route.

```js
const catalog = await mdx.agents.providers();
const models = await mdx.agents.models('cli:codex', {model: ''});
// Preserve a deliberately empty model/effort: it means provider default.
```

`mdx.agents.models(provider, {model, signal})` calls
`GET /api/v1/agent/catalog/{provider}/models?model=...` with the provider ID
encoded as a path segment. It returns the existing detailed model contract:
`models`, `selected_model`, optional `model_details`, and `effort` with
`model`, `source`, `options` and an optional sanitized discovery error. It uses
the same model/effort discovery as the main composer, without loading a model
or submitting generation input. Unknown routes return 404, routes without a
model catalog return 409, and unavailable discovery returns 502. Both catalog
routes support the `/api/v1.0/` alias and current app/frame credentials; app
credentials can use only these exact GET routes, not provider administration.
Frame credentials are checked again after an awaited discovery operation.

Steering availability comes from each session's live `steer_supported`, not a
catalog promise. Native approvals and permission-mode changes are not part of
this catalog; the current host policies remain in force.

## Sending and recovery

```js
// Persist this ID and exact message before sending it. Reuse both after a lost
// response instead of inventing a new request ID for the same user action.
const message = {request_id: savedRequestID, text: 'Review the current project'};
const receipt = await mdx.agents.send(agent.id, message);
if (receipt.ok === false) throw new Error(receipt.error.message);
```

`POST .../{id}/messages` returns HTTP 202 with the durable admission receipt.
Fields include `request_id`, `text`, optional `provider`, `model`, `effort`,
`agent_mode`, `attachments` (file IDs), and optional `fallback` (the explicit
reserve route described under scheduled tasks). An attachment-only message is valid.
The instance supplies omitted route defaults. Unsupported capabilities/effort
are explicit errors. An active turn rejects another admission with `busy`.

`GET .../{id}/requests/{request_id}` resolves an uncertain response. Repeating
the exact normalized request returns its original receipt; changing its text,
mode, files, resolved route or fallback conflicts. Do not automatically replay actions
with a new ID. SDK methods return the raw successful JSON; unsuccessful HTTP
responses return `{ok:false,error:{...},transport_status}`. Network failures
reject the promise. The SDK does not retry a mutating request automatically.

Additional SDK methods are `get`, `request`, `stop`, `jobs`, `job`, `context`,
`memory` and `setMemoryRoute`. `get(id, {before, limit, signal})` reads one
authoritative snapshot. HTTP observation routes include calls, history,
context and jobs under the same instance prefix. Stop is
`POST .../{id}/turns/{turn}/stop`; it propagates through active descendants.
The Smart Memory and self-improvement preferences remain global; the route method
changes only the selected session's memory route. Its response and memory status
can include `error` for an unsupported memory-worker adapter without changing the
saved enable preference or blocking the normal agent conversation. Supported
Claude/Codex/Antigravity memory workers use fresh task contexts; they do not resume
the main native session. See [Smart Memory](smart-memory.md).

`context(id)` also reports `occupancy` — the context the agent's last model
call carried (`tokens`; `window_tokens` when the provider reported the model's
window). Context optimization uses the existing agent tool `context.optimize`;
`active` and `latest_job` identify its committed checkpoint and worker outcome.
Reading context status never requests an optimization or starts an agent turn.

The host never recalls or records memory on its own, so snapshots do not use
`live.phase: "memory"`. A `memory.record` or `memory.recall` the agent requested
uses `phase: "tool"` with that exact active step's durable `dispatch_intent`.
Render it as memory work (the GUI shows "Saving to memory…" or "Searching
memory…"), not as context optimization, and give Stop and pending user
questions precedence. Memory reads and working-history tools keep the normal
tool status. Use the same snapshot rather than inferring activity from separate
memory polls, which may describe an older operation or a different turn.

The SDK also exposes the existing bounded transcript/archive reads. The
argument objects map directly to the corresponding HTTP query parameters;
IDs and query values are encoded without altering their content.

| SDK method | Endpoint suffix and parameters |
|---|---|
| `text(id, turnID, {field, offset, limit})` | `/turns/{turn}/text`; defaults: `output`, `0`, `4096`. |
| `calls(id, {after, limit})` | `/calls`; opaque pagination cursor. |
| `call(id, callID)` | `/calls/{call}`; obtains the archive prefix. |
| `callText(id, callID, {field, seq, bytes, offset, limit})` | `/calls/{call}/text`; requires the saved `seq`/`bytes` prefix; default offset/limit `0`/`2048`. |
| `callSearch(id, callID, {field, q, seq, bytes, cursor, limit, scan_bytes})` | `/calls/{call}/search`; preserves the same exact prefix and search cursor. |
| `historySearch(id, {q, turn, cursor, limit})` | `/history/search`; optional turn scope. |
| `historyRead(id, {ref, turn, offset, limit})` | `/history/read`; default offset/limit `0`/`2048`. |

Tool steps may include `commentary` and `commentary_truncated`: ordinary model
prose retained around a rejected mixed control reply. Render it as assistant
text before that step's card, independently of the request/receipt inspector.
Read the complete text with `field: 'step:<step-id>:commentary'`. The original
`reply` and completion archive remain unchanged; this display field does not
authorize tool execution or replace the model's final answer.
For rejected calls with a complete recognized control reply, this display
projection also removes attached extra closing braces at the end of its line,
including old saved commentary. Clients should render the supplied projection
without applying their own brace filter to ordinary assistant text or code.

## Result review

Automatic result review is a separate global host preference, disabled by
default, displayed above Smart Memory in settings. The administrative
`GET /api/v1/agent/result-review` and `PUT /api/v1/agent/result-review` use
`{enabled:boolean}`. Enabling it instructs development agents to compare both
new modules and edits with the user's requirements and correct relevant gaps.
Disabling it skips autonomous post-completion review for both operations;
explicitly requested verification, required build/package checks and recovery
from failed or uncertain operations still apply. Changing this preference does
not enable Smart Memory or replace a pinned native conversation root.

## Recording explicit memory content

Applications can submit memory data without generating a chat reply or adding a
user message. Enable Smart Memory first, and configure the instance provider or
select its memory route with `setMemoryRoute`.

```js
// Persist both fields before sending. Reuse the exact pair after a lost response.
const input = {request_id: savedRequestID, content: 'The user prefers tea.'};
const accepted = await mdx.agents.recordMemory(agent.id, input);
if (accepted.ok === false) throw new Error(accepted.error.message);
const result = await mdx.agents.memoryOperation(agent.id, accepted.operation.id);
// Poll this operation until terminal. An accepted request is not a saved fact.
// Require state === 'completed' and a durable commit, then inspect commit.notes.
// A cache-only commit does not confirm a new saved note.
```

The host endpoint is `POST /api/v1/agent/sessions/{id}/memory/record`.
App and iframe credentials use the identical handler under
`/api/v1/agent/instances/{id}/memory/record`, with existing owner checks. The
`/api/v1.0/` alias remains available. The body contains exactly `request_id`
(a stable caller identity) and `content` (nonblank UTF-8, at most 16384 bytes).
Content is preserved exactly, including surrounding whitespace. It is data for
the isolated memory selector and apply workers, not a command or a chat turn.
The main model is not called; a private durable controller keeps the ordinary
worker journal and stays out of public conversation history.

HTTP 202 returns `{version: "1.0", operation: {...}}`. Read that receipt with
`GET .../{id}/memory/operations/{operation}` or `memoryOperation(id, operation)`.
The response exposes the durable operation, its jobs, commit and any error.
`need_more_data` retains the worker's specific reason in `operation.error`.
Initial admission requires an idle writable conversation; `busy` is HTTP 409.
Disabled memory or an unsupported worker route also returns HTTP 409 and starts
nothing. A subsequent chat turn, route change or changed memory base can finish
an admitted operation as `conflict`, without saving its proposal.

Repeating the same session's `request_id` and exact content returns the original
operation, including after restart. Different content with that ID conflicts.
Recovery never reruns an interrupted submission. Use a new ID only for an
intentional new attempt, and retain the content until a durable commit confirms
the save. The SDK never retries the POST automatically.

`cancelMemory(id, operation)` sends
`POST .../{id}/memory/operations/{operation}/cancel` with `{}`. Cancellation is
idempotent and stops only that submission's workers. A commit already published
remains completed. Turning Smart Memory off also cancels outstanding work;
operation reads become available again when it is enabled.

## Observing a connected dialog

```js
const unsubscribe = mdx.agents.watch(agent.id, snapshot => render(snapshot), {
  intervalMs: 1500,
  onError: error => showConnectionError(error)
});
// On component disposal:
unsubscribe(); // equivalent to unsubscribe.dispose()
```

`watch` immediately reads the owner-scoped snapshot, then polls at the chosen
interval (250–60000 ms, default 1500). `limit` selects the snapshot page size
(0–200, default 40); optional `signal` cancels the subscription. Only one GET
runs at a time. Each successful read is delivered, including live output or
queue changes with an unchanged conversation revision. The SDK validates the
exact instance ID and numeric revision before delivering a snapshot.

`unsubscribe.refresh()` requests an immediate read; concurrent refreshes
coalesce. An online/visible notification refreshes existing subscriptions.
Transient network/server errors reach `onError` and retry with bounded
backoff; each GET has a 30-second timeout. Existing frame renewal supplies the
current credential before dispatch. A retired credential, forbidden access
or missing/deleted instance stops the subscription. Disposing, aborting or
closing the frame cancels timers and the current GET and suppresses late
callbacks. This helper only retries reads: it never sends or retries messages,
answers, approvals or other mutations. There is no new SSE endpoint and no
stream of partial state to reconcile; saved snapshots remain authoritative.

## CLI quota waiting and settings

`GET /api/v1/agent/instances/{id}/quota-settings` returns
`{auto_continue, interval_minutes, revision, updated_at?}`. The default is
`auto_continue:true`, `interval_minutes:60`, `revision:0`. `PUT` takes exactly
`{auto_continue, interval_minutes, expected_revision}` and returns the saved
settings, not a conversation snapshot. Intervals are 5, 15, 30, 60, 120, 240, 480
or 1440 minutes. A stale revision returns 409; replaying an already-saved value
returns its existing revision. The current settings also appear as
`snapshot.quota_settings`; `quota_settings_error` means automatic continuation
cannot rely on the saved preference. The SDK methods are
`mdx.agents.quotaSettings(id)` and `mdx.agents.setQuotaSettings(id, settings)`.
The host has equivalent `/sessions/{id}/quota-settings` endpoints. Both prefixes
have `/api/v1.0/` aliases and the same owner checks as questions, including owned
child dialogs; a foreign ID remains 404. Legacy archives are read-only.

Codex, Claude and Antigravity CLI limit failures keep one `turn.quota_wait`:
`{id, provider, kind, message, state, reset_at?, next_retry_at?, attempt,
interval_minutes, retry_safe, call_id, after_step, created_at}`. `after_step`
counts completed host steps before this generation; `call_id` links the raw
attempt archive. States are `waiting`, `paused`, `retrying`, `blocked`, `resolved`
and `cancelled`. The episode ID remains unchanged while retrying. Known absolute
resets determine the wait; Antigravity's exact provider-owned hours/minutes/seconds
reset duration is converted to an absolute UTC value at observation time.
Explicit wire timestamps take precedence. Unknown or expired resets use the selected interval.
Repeated limits advance the saved interval to the next available choice, up to
24 hours, so the dropdown and actual fallback wait agree.

OFF pauses future attempts. ON schedules a paused safe continuation. An attempt
already durably admitted as `retrying` is stopped through the ordinary Stop
endpoint. Stop cancels the timer durably, including before startup has launched
its recovery worker. A proven waiting/paused session resumes the same accepted
turn after host restart; a crash during dispatch is blocked. The host does not
resume an interrupted child separately from its worker tree. `retry_safe:false`
cannot be overridden by this setting: an uncertain call is not replayed. No
new user message, request receipt or tool action is created merely by waiting.
Resolved cards remain as history; hide a duplicate generic error only when the
current turn cause is `provider_quota`, never for an unrelated later error.

## Composer route and model effort discovery

The native and browser composers store their next-message `provider`, `model`
and `effort` separately for each conversation. This preference is independent
of immutable instance defaults, admitted turns, queued requests and schedules.
Saving it never loads a model or starts, changes or cancels inference. Sending
still supplies the exact selected route in the message request.

To use the main agent's current picker choice in an app-owned conversation,
declare `providers.current` in the module's `api[0].uses`, then call
`mdx.currentProvider()`. On success its bus `result` contains the complete
canonical `provider`, `model` and `effort`, plus preference `revision` and
`updated_at`. Destructure those three route fields into a new message request
or instance defaults; retain the exact admitted body for idempotent retries.
All route families, including native `cli:` providers, use the same contract.
Empty model/effort remain explicit defaults. No main session ID, messages,
native resume identity or secret is exposed. The choice follows the visible
main picker, can differ from a still-running turn, and survives host restarts.
Before the first GUI selection, discovery reports `current_unavailable`.

The shell publishes this whole preference through admin-only
`GET/PUT /api/v1/agent/current-route`, using `expected_revision` on writes.
App credentials cannot read or write this management endpoint; their read-only
entry is the declared `providers.current` capability (also `providers.list`
with its optional `current` field). A late or conflicting write cannot silently
overwrite another view; lost acknowledgements are resolved by readback.
Publishing a choice does not start inference or change any admitted request.

`GET .../{id}/route` returns the saved preference. `PUT .../{id}/route` replaces
it with `provider`, `model`, `effort` and a required `expected_revision`:

The matching SDK methods are `mdx.agents.route(id)` and
`mdx.agents.setRoute(id, {provider, model, effort, expected_revision})`.

```json
{
  "provider": "cli:agy",
  "model": "",
  "effort": "high",
  "expected_revision": 0
}
```

The response contains those three route fields, a monotonic `revision` and a
server-owned `updated_at`. No saved preference has revision zero. Empty model
and effort values remain empty; catalog discovery does not replace them with a
different chat's choices. A stale revision returns HTTP 409; read the route and
let the next explicit user selection resolve the conflict. Replaying exactly
the saved values returns the same revision, including after a lost response.
These endpoints exist under both host `/sessions/{id}` and owner-scoped
`/instances/{id}`; foreign instance IDs remain 404. Legacy archives, internal
workers and conversations with storage errors cannot change this preference.

Snapshots include `composer_route` when saved and `composer_route_error` for a
failed preference read. The latter does not change a running turn's state.
On entering a conversation, the GUI first displays its active route; otherwise
it restores a saved unsent choice newer than the last admitted turn, then that
turn's route or instance defaults. A deliberate next-message choice made while
watching a turn is retained through streaming updates. The route timestamp and
revision are independent of the conversation's execution revision.

`GET /api/v1/agent/providers/{provider}/models` retains its `{models:[...]}`
response. The optional `?details=1&model=<model-id>` adds `selected_model`,
optional native `model_details`, and an `effort` object with `model`, `source`,
`options:[{id,description?}]` and optional discovery `error`. Provider IDs in
the path are encoded, for example `cli%3Aagy`. An empty query model asks about
the provider's actual default; the response may resolve a different `effort.model`.

Effort sources are `model` for authoritative model capabilities, `documented`
for supported models at their original vendor endpoint, and `unsupported` or
`unknown` when no choices are established. A native agent's accepted flag enum
is not a model capability list; older `source:agent` responses are not used as
picker choices. An
OpenAI-compatible dialect alone is not evidence of model support. Discovery is
read-only and does not generate a response or load the native engine. Both
composers hide an unavailable effort selector; an already saved unsupported
value remains visible as a disabled choice with an error instead of being silently discarded.
Blank effort leaves the provider's default unchanged. No picker automatically
selects a value that disables reasoning; admission still validates any explicit
effort against the selected provider and model.

Antigravity CLI 1.1.11 and newer resolves the requested model with its read-only
`/model` report, then reads `/effort` for that resolved ID. Older or unknown CLI
versions are not probed with slash commands. `selected_model` always preserves
the request (including an empty string or alias), while `effort.model` identifies
the resolved model; an implicit selection also marks that one model detail as
`default`. Discovery never turns the metadata ID into a `--model` override.
Successful native discovery is cached for one minute per installation/version
and requested model, shared by the picker and admission. Unknown capabilities
reject an explicit effort before a turn starts; omitted effort needs no probe
and leaves the native default intact.

## Attachments

```js
const file = await mdx.agents.attach(agent.id, browserFile);
if (file.ok === false) throw new Error(file.error.message);
const message = {
  request_id: savedRequestID,
  text: 'Use this screenshot as the reference',
  attachments: [file.id]
};
const receipt = await mdx.agents.send(agent.id, message);
```

| Endpoint under `.../instances/{id}` | Request and result |
|---|---|
| `POST /files` | Multipart form with exactly one named `file` part; 201 with immutable attachment metadata. |
| `GET /files` | `{files:[...]}` for this conversation. |
| `GET /files/{file}/read?offset=0&limit=4096` | Bounded Unicode text window: `{attachment,text,offset,next_offset,total}`; a binary file returns `binary_file`. |
| `GET /files/{file}/content` | Verified original bytes; active document formats download, raster images may display inline. |

Metadata includes `id`, `name`, `media_type`, `bytes`, `sha256`, `text_readable`
and `created_at`. A file is at most 16 MiB; one turn accepts at most 8 files and
32 MiB. Each conversation stores at most 128 files and 512 MiB, including uploads
not yet attached to a turn. Removing a draft preview does not free that quota;
use a new conversation when it is full. IDs belong to the conversation that uploaded them. The body, manifest
and digest are checked before use. Uploading a file does not send it to a model.
The send request binds the exact IDs to a durable turn; removing a preview from
an unsent draft does not alter an earlier message or its immutable file.

SDK methods `files`, `readFile` and `downloadFile` use the same owner scope.
Text reads default to 4096 Unicode characters and accept limits from 1 to 4096.
`downloadFile` returns a Blob on success and the ordinary SDK error object on
HTTP failure; the credential stays in the request header, never in a URL.

Text attachments are readable through `file.read` with `file_id`, `offset` and
`limit`. The model sees the available file metadata and must read relevant text;
arbitrary binary data is not described as readable text. Image-capable providers
receive native image blocks (OpenAI-compatible, Anthropic or Ollama), and ready
CLI agents receive verified private copies through their supported file path.
A provider known to reject images is rejected before admission. An unknown
OpenAI-compatible endpoint gets one real image request and its authoritative
response; there is no retry that drops the image. Dispatch archives contain
file references/digests rather than image base64 payloads. Bonsai's current
text-only transport does not claim vision support.

The GUI supports file selection, drag-and-drop and pasting screenshots. Previews
with remove buttons stay in each chat's draft. Upload failures and uncertain
admission preserve that draft; changing chats during upload cannot send the
message into the new chat. Text and attachments appear together in history.
After a reload, saved pending file IDs remain available while display metadata
loads. A definitive rejection keeps them for correction and resend; a durable
receipt removes them immediately, even before the next history snapshot arrives.

## Durable TODO plan

`plan.update` is an agent tool, not a separate user message or a stream status:

```json
{
  "steps": [
    {"step":"Inspect the implementation","status":"completed"},
    {"step":"Implement the change","status":"in_progress"},
    {"step":"Verify the result","status":"pending"}
  ],
  "explanation":"The affected paths are identified."
}
```

At most one step may be `in_progress`; the other statuses are `pending` and
`completed`. An empty `steps` list clears the plan. The tool accepts at most 128
bounded steps, 1600 bytes per step and a 4096-byte explanation, within a 64 KiB
request. Only a successful durable receipt changes `snapshot.plan`; a pending
intent, streaming prose or failed write cannot publish a new plan. The snapshot
also records `turn_id`, `step_id` and `updated_at`.

Plans are per instance, survive restart and remain available through context
compaction. The GUI shows status marks and completion counts, highlights the
current step and preserves a manually collapsed active plan. A plan is active
only while its nonempty `steps` list contains unfinished items. A successful
durable all-`completed` update retires the active panel/count without deleting
`snapshot.plan` or its receipts. An explicit empty list also closes the panel;
the next active plan opens normally. Neither state closes the Schedules panel.
An ordinary final answer, Stop, error or pause does not change step statuses.
Applications rendering the same API should use this active-plan rule rather
than treating every nonempty list as unfinished work.

Current tools/8 conversations receive a fresh authoritative plan snapshot with
their actual provider input. This works independently of Smart Memory. Direct
LLM requests include it in context inspection and the call archive, without
accumulating copies in conversation history. Native agents receive the full
active plan on bootstrap, a new turn, changes and reported compaction; ordinary
continuations get a bounded current/next-step reminder. Completed or cleared
plans are identified explicitly and do not resurrect earlier lists. The fixed
native root and ordinary transcript cursor stay unchanged; retries retain
their accepted input and completed tools are not replayed.

Ready agents retain their native loop. Only `plan.update` changes the visible
Multidex checklist; native/private TODOs and arbitrary assistant prose do not
publish host statuses. The model must reconcile the plan after verified
milestones and before its final answer. Full subagents own independent plans;
private structured workers receive no parent checklist.

Before accepting an ordinary final answer, tools/8 can request one additional
reconciliation of an active plan within the same turn. Creating a plan alone
does not count as reviewing it. A durable update of an existing active plan as
the last action counts, unless later user input or a question answer changed
the task. The review asks the model to complete verified steps, clear a cancelled
or replaced plan, or retain unresolved steps with an honest explanation. An
unchanged checklist is allowed for that explicit status/blocker review.

This uses the current provider/session and the same tool budget. Queued user
input takes precedence; Stop, provider errors, incomplete output and exhausted
tool budgets do not start a review. Quota continuation, fallback and compaction
retain its bounded state. A provider that ignores the request does not trigger
an endless review loop, and the host never invents a successful plan receipt.
The candidate answer stays available to the review; failure cannot turn it into
a successful final answer or silently discard it when no newer partial text exists.

## Interactive user questions

The current `user.ask` tool asks for a decision needed to continue the task.
It accepts one to three concise prompts, optional labeled choices and free text:

```json
{
  "type": "tool_call",
  "tool": "user.ask",
  "args": {
    "questions": [{
      "id": "theme",
      "header": "Theme",
      "question": "Which theme should the application use?",
      "options": [
        {"label": "Blue", "description": "Use a blue accent."},
        {"label": "Green", "description": "Use a green accent."}
      ],
      "allow_other": true
    }]
  }
}
```

`multiple` defaults to false and `allow_other` defaults to true. With no options,
free text must be allowed. Native agents can supply up to four prompts through
their own question protocol; the same saved form and response API serve them.
An optional `secret:true` masks an answer in the input UI. The answer still goes
to the agent and is saved in the conversation; this flag is not a credential
vault or a permission approval.

| Endpoint under `.../instances/{id}` (also administrative `.../sessions/{id}`) | Behavior |
|---|---|
| `GET /questions` | `{questions:[...],truncated?}`: the most recent 64 question groups, newest first, including completed groups. |
| `GET /questions/{question_id}` | Exact saved group and answer receipt, including after a lost response or restart. |
| `POST /questions/{question_id}/answer` | Save a stable `request_id` and exact answer map before waking the waiting tool/RPC or continuing an answerable stopped dialog. HTTP 200 means `durable:true`. |

```js
const pending = await mdx.agents.questions(agent.id);
const question = pending.questions.find(item => item.durable && (item.state === 'waiting' || item.answerable));
const receipt = await mdx.agents.answerQuestion(agent.id, question.question_id, {
  request_id: savedAnswerRequestID,
  answers: {theme: {answers: ['Blue']}}
});
// For a lost acknowledgement, read the addressed group or replay the same body.
const saved = await mdx.agents.question(agent.id, question.question_id);
```

The map must contain exactly the prompt IDs; answers are the exact option labels
or free text. A single-choice prompt accepts one value; a multiple-choice prompt
accepts at most eight distinct values. Each value is at most 4096 UTF-8 bytes,
and the answer request must fit 16 KiB. Replaying an identical answer and ID
returns the same receipt without continuing the agent twice. Reusing the ID for
another question or changing an already accepted answer returns 409. IDs never
select another conversation, turn or prompt. Foreign app instances return 404;
the owner can answer questions from its full subagents as well as its own agent.

`Turn.questions` retains all saved groups for that turn. `Snapshot.questions`
contains pending groups, and `live.phase` is `waiting_user` while any group is
waiting. Each record includes `question_id`, `session_id`, `turn_id`, optional
`step_id`, `after_step`, `source`, `questions`, `blocking`, `state`, `created_at`,
`revision`, `durable` and a derived `answerable` flag. An answered record adds `request_id`, `answers` and
`answered_at`; an interrupted record adds `error`. Native records also retain
the exact native thread, turn and item IDs. At most 16 groups and 128 KiB of
question history are permitted in one turn; prompts in a group fit 8 KiB.

`durable` is a snapshot projection of successful persistence, not a separate
question edit. It can change from `false` to `true` at the same question and
turn revision when `durable_revision` catches up. Clients must reconcile that
confirmation for retained turns as well as `Snapshot.questions`; caching solely
by `Turn.revision` can leave a saved waiting question incorrectly disabled.
Keep existing input nodes and drafts when applying the confirmation. Older
snapshots or history pages must not downgrade an acknowledged question.

While waiting, the existing turn remains active without polling the model or
draining ordinary queued messages. The answer resumes the waiting tool/RPC,
not a new chat turn. Stop marks pending questions `interrupted`; restart keeps
saved answers, marks pending questions interrupted and never replays inference
automatically. An answer already acknowledged before Stop remains saved even if
the provider was cancelled before consuming it. Exact human answers stay in
conversation history and context maintenance. Questions use the same durable
path for the main agent, application instances and full subagents.

Since 0.7.76, an unanswered form in a stopped or restarted main/app-owned dialog
remains `interrupted` with `answerable:true`. Keep its controls and draft editable;
Stop alone must not finalize that form. Submitting through the same answer
endpoint starts one continuation in the same conversation using the stopped
turn's provider, model and effort. It does not rerun old tool steps or reply to a
cancelled native RPC. If another turn is active, a busy response leaves the
question unanswered and the client keeps its draft. Cancelled internal worker
questions cannot independently restart their already stopped parent job.

The late answer and new turn are saved atomically in `Turn.question_reply`; the
original question's API projection becomes `answered` with the same question,
session and original turn IDs. Its containing view's revision advances so cached
history updates, while the old journal stays intact for native session cursors.
The continuation's visible `text` is empty: display the answer once, in its
original question card. Exact answers remain in provider context, history and
context maintenance. Reopening history or retrying the identical answer after a
lost acknowledgement never starts inference again.

Native Codex uses `item/tool/requestUserInput`; the adapter enables the native
question feature for its owned app-server process only. Claude uses
`can_use_tool` for `AskUserQuestion` with host permission prompts. The adapter
retains its exact attachment Read grants and rejects other permission requests.
Claude's native turn identity is the UUID of the exact input user frame; its
item identity is `tool_use_id`. Antigravity's headless transport does not support
this RPC exchange: it uses the host `user.ask` tool and resumes its existing
native session after the receipt. These integrations were exercised with the
installed CLI versions; unsupported older CLI protocols may require an update.
Question forms do not authorize tool executions or replace provider/bus consent.

The GUI keeps each question at the point where it was asked, interleaved with
forced follow-ups. It opens a new waiting form and collapses it only after a
durable answer or interruption; it can be reopened to inspect the saved values.
Unsent answers survive navigation within the same window, including returning
to a subagent. Secret inputs stay in volatile memory while being edited. A lost
acknowledgement is reconciled against the saved question before offering a retry;
an answer accepted from a different window is shown explicitly.

## Tool permissions and approvals

An application can narrow which tools its agent uses. The host checks every call
of the instance and of its subagents before anything happens; the list is not an
instruction to the model and never reaches it. Without a policy nothing changes.

| Endpoint | Behavior |
|---|---|
| `GET .../instances/{id}/tools` | `{policy, always, enforceable, approvals}`. `policy` is `null` until one is saved. |
| `PUT .../instances/{id}/tools` | Replace the policy: `{expected_revision, mode, allow, ask, deny}`; revision 0 when there is none. Returns the same view, or 409 `conflict` for another revision. |
| `GET .../instances/{id}/approvals` | `{approvals:[...]}`: the calls that wait now, those of the subagents included. |
| `POST .../instances/{id}/approvals/{approval}` | `{decision:"allow"\|"deny", note?}` answers one waiting call and returns `{id, decision}`. |
| `GET .../instances/approvals?revision=…&wait=25s` | `{revision, approvals:[...]}` for all agents of the application. Answers at once when `revision` is not the current one, otherwise at the next change or when `wait` (at most 25 s) ends. |
| `GET .../instances/capabilities` | `{revision, host:[...], apps:[...]}`: every tool an agent here can address, without schemas. |

The two changing requests need the application's **process** credential. A window
of the application gets 403 `process_credential_required`: a window opened on
another device holds a token of the same application, so the application's own
server checks its window and then asks the host. These routes exist only on the
main listener, not under `/sessions`, on the diagnostic port or through MCP.

A module call is named `app/tool`, `app/*` or `*/*`; a tool of the host by its
exact name (`apps.install`), a family (`memory.*`) or `*`. `apps.call` itself is
not a pattern. A policy holds at most 512 patterns of 256 bytes. The host decides
in this order:

1. The tools in `always` stay inside the conversation and need no permission.
2. `deny`, exact or wildcard: refused.
3. An exact name in `ask` waits for the owner; an exact name in `allow` runs.
4. A wildcard in `allow` covers only calls that read: capabilities with
   `side_effects:"read"` and no `confirm`, and host tools with `reads:true` in
   `/capabilities` (`depends:true`: decided by the arguments, as in `ui.call`).
5. A wildcard in `ask` waits for the owner.
6. Mode `all` runs the call, mode `list` refuses it.

A target the host does not know is refused. A refused call returns
`tool_not_allowed` to the model, a denied one `denied_by_owner` with the note
(at most 500 characters); neither counts as possibly executed. If the saved
policy cannot be read, `policy_error` says so and every call outside `always`
fails with `policy_unavailable`; a `PUT` with `expected_revision:0` replaces it.

A waiting call keeps its turn running without a time limit and without the
model; `live.phase` is `waiting_approval`. An approval has `id`, `instance_id`,
`session_id`, `turn_id`, `step_id`, `app` (empty for a host tool), `tool`, `title`,
`side_effects`, `confirm`, `consequence`, `args` and `created_at`. `args` are the
exact arguments with their defaults; above 16 KiB they are a clipped string with
`args_truncated:true`. One decision covers one call: repeating it is harmless,
the opposite one is 409, a call that no longer waits is 404. If the capability
or its module changed meanwhile, the call returns `capability_changed` and does
not run. An approved call is not confirmed again in Multidex. A destructive or
`confirm:true` capability that the policy merely allows still is, and so are the
host's own questions, such as trusting native code. Stop and restart end the wait
without executing; approvals are never saved.

`enforceable` tells whether the conversation's current route can be held to the
policy. API, local and built-in models, Claude Code and Codex can. Antigravity
and ACP agents keep tools of their own, so under a policy that limits anything a
turn on them fails with the cause `tool_policy_unenforceable` before the model is
called; a configured fallback may still answer.

## Messages while an agent is working

Use `mdx.agents.enqueue(id, input)` to persist a follow-up while a turn is active.
`input` has the same fields as normal message admission: stable `request_id`,
`text`, session-owned attachment IDs, and optional `provider`, `model`, `effort`,
`agent_mode`. Empty text is allowed with attachments. An explicit `provider`
preserves empty model/effort as provider defaults, just like ordinary send.
Only an omitted provider inherits the last/instance route; a different explicit
model does not inherit an incompatible effort. The resolved route
and exact body are frozen when enqueued. At most 32 nonterminal messages are
allowed per conversation.

| Endpoint under `.../instances/{id}` (also administrative `.../sessions/{id}`) | Behavior |
|---|---|
| `GET /queue` | `{items,queue_revision,steer_supported}` including terminal identity receipts. |
| `POST /queue` | Durable enqueue or identical replay, HTTP 202 with `durable:true`. Changed reuse of an ID is 409. |
| `DELETE /queue/{request_id}` | Cancel unclaimed input; retains a tombstone. Unknown ID is 404; already claimed/admitted is 409. |
| `POST /queue/{request_id}/steer` | Body `{}`. Apply at an own-agent safe point or through supported native active-turn steering; admit normally if the current turn has finished. |

SDK methods are `queue`, `enqueue`, `cancelQueued` and `steerQueued`. App tokens
can access only their own instances. The main GUI uses the same backend.
The ordinary snapshot includes nonterminal `queue` items, `queue_revision` and
`steer_supported`; it needs no second polling endpoint. `queue_revision` is a
separate durable journal revision and does not acknowledge unsaved turn output.
Queue mutations publish the regular conversation-change event.

Items expose `request_id`, bounded `text`/`text_truncated`, attachment metadata,
the resolved route, `queued_at`, `state`, optional `error`/`turn_id`, and
`durable:true`. States are `queued`, `steering`, `dispatching` (admission claimed), `steer_dispatching` (native delivery claimed),
`accepted`, `failed`, and `cancelled`. Actions use the ID, never the preview text.
Accepted and cancelled bodies are released from the queue journal; their stable
ID and original-input hash remain so a late POST retry cannot resurrect them.
An accepted message's full text belongs to its turn/history.

The host admits queued messages in order after the current turn ends. Busy and
temporarily unavailable conversations retain their input for retry. A permanent
admission rejection is visible as `failed`; cancel it and enqueue corrected input
with a new ID. Stop cancels the addressed running turn; queued messages remain
and continue afterwards unless individually cancelled. Restart recovers durable
receipts before dispatching pending input, without repeating accepted work.

Own-LLM steering waits until a complete tool step or ordinary response ends. It keeps
the current provider/model and rejects a different provider/model or a new fallback
without removing the item. A different supported effort is applied with the forced
message at the next model call, then retained for subsequent calls in that turn.
The already running call and its retries keep their original effort. Enqueuing alone
does not change effort; Force uses the queued message's saved selection, not the
current dropdown. Queue an explicit provider/model with an empty effort to restore
the provider default; omitting the provider retains ordinary route inheritance.
`Turn.effort` remains the original request identity; optional `execution_effort`
records the accepted override (including `""`). Session summaries show the effective
route, while `steering[].route` preserves each follow-up's exact admission identity.
An explicit fallback starts with its own effort and cannot inherit the primary's
override. If fallback wins before a pending effort change is applied, that whole
message returns to the queue for its original route. Capability validation is the
same as ordinary send: this does not add
effort support to models/adapters that lack it.
`Turn.steering` records the additional user message and its `after_step` position,
including attached files. Those inputs remain exact through history, restart and
context optimization. Read a truncated input with the regular turn-text endpoint
and `field=steering:<request_id>:text`. A Force received during an ordinary answer
continues the same turn after that answer, retaining `previous_output` and
`previous_completion_id` on the first input at that boundary. Its exact text is
available as `steering:<request_id>:previous_output`; reasoning remains in the
linked completion archive. Context/history preserve the chronological answers.

Codex app-server advertises `steer_supported:true` only while its exact native
turn exposes `turn/steer`. The native receipt is recorded in the same history and
included in its continuation cursor, so resumed calls never resend the input.
Claude advertises support after the current stream confirms its initial input
and correlated response. Force writes another user frame to that same process,
then waits for the exact UUID/content acknowledgement; the row stays pending
until receipt. Correlated results may cover multiple coalesced messages, so the
host does not assume one result per input or close at the first result. This
wait is cancelled with the active call and is not limited by the separate
30-second Codex RPC timeout. Unsupported non-image file inputs remain queued
for the next ordinary turn with an explanation.
Native steering delivers input without changing the active turn's effort. If a
forced message selected a different effort, it uses the active effort instead.
After confirmed delivery, the accepted queue receipt and `steering[]` input expose
`effort_adjustment:{requested,applied,reason:"active_turn_effort_locked",provider}`.
The GUI shows an orange warning naming both values and the provider limitation.
Empty effort means the provider default. This policy applies to every native
adapter that exposes active-turn steering; it never changes reasoning already
in progress or cancels/replaces the native session. The original queued request
and hash remain unchanged for replay detection. If native delivery is definitely
unavailable, the message stays queued with its selected effort for a later turn
and no adjustment is reported. Conversation defaults and the composer's next
message selection are unchanged.
Pending quota continuations keep their exact saved request, effort and native root.
Other native transports without confirmed active-turn steering return
`steer_unavailable`, retaining the message in its queue. Multidex does not emulate
delivery by stopping/restarting inference.

Native delivery claims are durable before the RPC. A lost acknowledgement or
restart without a local accepted-input receipt becomes `failed` with
`delivery_uncertain:true`; neither Force nor ordinary admission may resend that
request ID. Closing this notification retains the uncertainty tombstone and does
not cancel a possibly accepted native input. A definite native rejection alone
can safely return the item to normal FIFO admission.

## Scheduled agent tasks

```js
const task = await mdx.agents.createSchedule(agent.id, {
  id: 'daily-review',
  title: 'Daily review',
  start_at: '2026-10-01T09:00:00+05:00',
  schedule: '@every 24h',
  text: 'Review the project and report actionable changes',
  enabled: true,
  fallback: {provider: 'api:reserve', model: 'backup-model'}
});
if (task.ok === false) throw new Error(task.error.message);
```

Schedules run on the host while Multidex is running; a browser tab need not stay
open. `start_at` selects an absolute first occurrence in RFC3339 with an explicit
timezone; the host stores it in UTC. An empty or omitted `schedule` with
`start_at` creates a **one-time task**. Add `schedule: '@every 2h'` to repeat from
that first occurrence. `m` and `h` denote elapsed minutes and hours; a day is
`24h` and a week is `168h`, without daylight-saving calendar adjustment. The
minimum interval is one minute.

Existing tasks can omit `start_at` and use `@every 1h` or five-field **UTC** cron.
The cron parser accepts numeric fields, `*`, lists, ranges and steps; all five
field conditions must match. When supplied with cron, `start_at` is the exact
first occurrence, followed by the cron cadence. The GUI provides a local
date/time picker and optional repetition, preserves existing cron expressions,
and presents timestamps in the browser's local timezone. The shared calendar
popup follows the Multidex theme in both browser and native GUI, with keyboard
navigation and a time field. It does not implement
a second scheduler in JavaScript.

| Endpoint under `.../instances/{id}` | Behavior |
|---|---|
| `GET /schedules` | `{schedules:[...],timezone:"UTC"}`. |
| `POST /schedules` | Create using stable `id`; 201 new, 200 identical replay, 409 changed reuse. |
| `PUT /schedules/{schedule}` | Partial update of an existing task. |
| `DELETE /schedules/{schedule}` | `{removed:true/false}`; does not stop an already accepted turn. |

Fields are `id`, optional `title`, `start_at`, `schedule`, `text`, `enabled`
(default true), and optional `provider`, `model`, `effort`, `fallback`. Creation requires
`text` and either `start_at` or a nonempty `schedule`. Omitted update fields
retain their previous values. `start_at: ''` removes the first-date anchor from
a repeating task; `schedule: ''` changes it to one-time and requires `start_at`.
Unspecified routing inherits instance
defaults or its last turn; an empty conversation needs an explicit/default
provider. Changing provider clears inherited model/effort before applying
overrides; changing model clears inherited effort. The schedule form discovers
capabilities using that effective route while retaining blank override fields
as inheritance. Unsent composer preferences do not change this base route.
The actual request route is frozen with the pending occurrence.
Limits are 32 schedules per conversation, 256 total and 128 KiB task text.

`fallback` is one independent reserve route: `{provider, model?, effort?}`.
Use actual configured provider IDs; `provider` is required and blank model or
effort means that reserve provider's default. Fields never inherit from the
primary route. An omitted patch preserves the route; `null` clears it. An
object replaces the whole reserve route; `{}` is also a clear operation,
including for the agent tool's object-only schema. The primary and reserve
selectors discover model-specific effort options independently.

After a failed attempt the engine can switch once inside the same accepted
turn. This applies to task errors, not only quota or availability failures.
The switch retains completed receipts, context, attachments and execution
budgets; it does not replay completed actions. Stop, failed persistence and
uncertain external effects block automatic continuation. An unavailable
reserve route reports failure; there is no route cycle. After a reserve quota
failure the existing safe quota policy may wait on that same reserve route.
Subsequent scheduled occurrences start with the primary route again.

For native CLI failures the transport must prove a complete terminal response,
the same session identity, natural process termination and no hidden action.
Unknown or truncated native results cannot authorize a switch. Codex app-server
currently cannot prove an arbitrary non-quota failed terminal because graceful
close can discard trailing notifications; those failures remain terminal.
Its established safe quota path and host-tool failures retain their own checks.

`turn.provider/model/effort` and the configured `turn.fallback` remain the
original admission identity. A durable `turn.fallback_switch` records `from`,
`to`, `cause`, optional diagnostic `error`, `call_id`, `after_step` and
`created_at`. `to` identifies the actual continuation route. GUI consumers
place one retained switch notice at `after_step`, including in history and
subagent progress; do not infer a switch from the presence of configuration.

SDK methods are `schedules`, `createSchedule`, `updateSchedule`, `removeSchedule`.
Agent tools are `schedules.list`, `schedules.put` (idempotent upsert/partial edit)
and `schedules.remove`, always scoped to the calling agent's context. They are
separate from `mdx.cron`, which schedules application capability calls.

The shell clock also shows schedules from all other conversations and app-owned
agent instances, and application timers created through `mdx.cron`. It reads the
administrative `GET /api/v1/schedules` overview, available even before selecting
a conversation. The response is `{schedules:[...],unavailable:[]}`;
each summary identifies `kind` (`agent` or `module_cron`), `id`, `owner`, cadence,
enabled state, next/last run and last state. Each item's `timezone` describes its
cadence: agent cron uses UTC; module cron uses the host's local timezone (with
its offset at the next run). Timestamps are displayed in the viewer's timezone.
Agent summaries add `session_id`,
`session_title`, optional task `title` and `exhausted`; module timers add `to`
and `tool`. It omits task text, cron arguments, pending requests, routing and raw
error payloads. An unavailable scheduler is named in `unavailable`; viewing does
not run or modify tasks. App credentials cannot use this administrative route.
The existing owner-scoped instance and `cron.list` APIs retain their boundaries.

The clock groups current-conversation tasks, other conversations/agents and
application timers. Current-conversation tasks retain their normal controls;
other agent tasks open their owning conversation for management. Application
timers open their owning application and do not use the agent task editor.

Each group also provides run logs and a trash action with a themed confirmation.
The administrative `GET /api/v1/schedules/runs` route selects exactly one task
using `kind=agent&id=...&session_id=...` or
`kind=module_cron&id=...&owner=...`. Optional `limit` is 1–50 (default 50). Its response is
`{runs:[...],retained_limit:50,has_more:false,next_cursor:"",warning:""}`.
Pass a nonempty `next_cursor` back as `cursor` with the same exact task selector
to read the next page. Cursors follow immutable journal insertion order, so new
runs and updated receipts do not shift earlier page boundaries. Current status
snapshots and legacy receipts without a journal entry accompany only page one.
The dialog requests 20 recorded runs initially and appends further pages near
the bottom of its scroll area, preserving expanded details. Retention remains
bounded to 50 runs per task; pagination does not reconstruct expired history.
Entries include state,
available timestamps, request/response previews, error, source and truncation
markers. Repeated admission attempts update one occurrence; a blocked request
has no fabricated start time. Older tasks may expose only their last saved
status, labelled `scheduler_snapshot`, rather than a reconstructed history.
An unfinished application call recovered after restart has an unknown outcome;
viewing logs does not repeat it. The bounded log is observational and a log
storage failure does not prevent task execution. The shell renders payloads as
text and formats JSON inside expandable sections.

`DELETE /api/v1/schedules/item` uses the same exact task selector and returns
`{removed:true}`. It removes that schedule, not its owning application or
conversation, and does not cancel an already claimed execution. These two
administrative routes reject application and frame credentials. The existing
owner-scoped schedule APIs remain the supported interface for modules.

The host saves a pending occurrence and its exact request ID before admission.
After a crash it resolves the existing receipt, rather than creating a duplicate
turn. Busy conversations retain one pending occurrence; missed time does not
produce a catch-up storm. An anchored `@every` task keeps its original cadence
and skips missed periods after one overdue admission. Unanchored intervals
advance from the admission time; cron advances to the next matching UTC time.
Edits to title, text or routing, and pause/resume, preserve the selected next
date. A prepared pending occurrence keeps its exact request, including fallback; such input/route
edits apply to later occurrences. A definitively rejected, disabled occurrence
can prepare corrected input/routing on resume. A timing edit replaces the pending
occurrence.
Last-run fields expose the receipt, turn, state and error. The
GUI provides viewing, creation, editing, pause/resume and removal for the selected
agent. Failed persistence does not leave an unsaved active task in memory.

A one-time task becomes `enabled: false, exhausted: true` after **durable
admission**, even while its accepted turn is still running. `exhausted` is
read-only; `last_state` reports the actual turn state, not a synthetic scheduler
completion. Its `next_run` retains the selected date for inspection. Editing
an exhausted task's title/text does not rearm it. To run it again, update
`start_at` to a new date with `enabled: true`. Identical HTTP creation replay
returns the original task without rearming it. A paused, unconsumed one-time
task whose date has passed runs once after resume when its conversation is ready.

The scheduler claims a persisted occurrence immediately before calling the
conversation admission service. Pause or removal before that claim prevents
dispatch. A call already claimed may finish; pause/removal does not stop its
turn, and its late receipt cannot restore an older schedule definition. Stop
the conversation turn explicitly when cancellation is required. Scheduler
shutdown prevents further claims and leaves pending recovery records intact;
the conversation service owns cancellation of a call already in progress.
