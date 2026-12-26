# Smart Memory

Smart Memory gives the agent two kinds of memory: the working history, an
editable view of the current chat's earlier records, and a shared Markdown note
tree that other conversations of the same owner can use. Neither changes the
saved chat history or the provider-call archive. The agent decides in each turn
whether it needs either; the host never looks up or records memory by itself.

## User controls

Memory is optional and off by default. Only the user's preference control
(Providers & settings) enables it; the model cannot enable it with a tool.
Self-improvement is a separate setting that works only while memory is on. The
Smart Memory panel opened from the composer shows the memory status and the
memory operations of the current conversation.

While a `memory.record` or `memory.recall` that the agent requested is running,
the turn status reads "Saving to memory…" or "Searching memory…". Memory reads
and working-history tools keep the normal tool status, and "Context
optimization…" means only context maintenance. Snapshots do not report
`live.phase: "memory"`.

Turning memory off cancels accepted record and recall workers, prevents late
commits and stops background regrouping. Notes, the lesson book, saved history
and the working-history journal stay, and edits already made to the working
history keep applying to model input. With memory off, requests carry no memory
announcement and no memory worker or store is initialized.

## What the model receives

In `tools/8` the root never names memory: it has no memory topic line, no
memory actions in its action index and no `memory` value in the
`instructions.read` topic enum. While the setting is on, the input carries the
Smart Memory announcement: a short hint, the memory topic line, the list of
memory actions and the complete `instructions.read` contract with the `memory`
topic. `memory.lessons` is listed only while self-improvement is on. Direct LLM
providers receive the announcement in the system text of every request and the
built-in engine inside its cached prefix. CLI agents receive it as host facts,
so their fixed system root does not change; a session gets it once and again
only after the text changes, a native compaction or a reseed. The text is
deterministic, so prefix caches and native sessions can reuse it. Turning
memory on in an open chat needs no new chat: the following requests carry the
announcement.

When the conversation's memory route uses a provider that memory workers do not
support, such as Cursor, a notice follows the announcement: `memory.record` and
`memory.recall` fail on this route, and the model must not claim that memory
saved or recalled anything.

While the setting is off, every `memory.*` call and `instructions.read` with
topic `memory` answer `disabled` ("Smart Memory is disabled in the user's
settings") before argument validation and without initializing memory, even
when an earlier request announced it. A CLI session that received the
announcement gets one disabling note; a session that starts with memory off
receives no memory input.

At the start of a `tools/8` turn with memory on, the host binds the
conversation's memory route, so status and application submissions name it. It
recalls nothing before an answer, after a context checkpoint or before a
worker, records nothing after a completed turn and inserts no lessons. A worker
receives only the materials its caller chose.

Historical `tools/7` is frozen: its root keeps the memory topic and actions
byte for byte, its topic keeps the request-ID-only `memory.record` contract,
and nothing is added per request. Earlier modes have no Smart Memory.

## Working history

The working history is the agent's editable view of the chat's completed
records. It equals the saved chat until the agent changes it. The saved chat,
the GUI and the HTTP history routes keep the original; model input and the
model's own history reads use the working history. Its tools exist only in
`tools/8`.

Records are the user messages and follow-ups, answers to the agent's questions,
tool steps and answers of earlier turns. The current turn is not part of it: its
actions stay available through their receipts and `results.read`.

```json
{"type":"tool_call","tool":"memory.history.search","args":{"query":"exit status 1"}}
```

```json
{"type":"tool_call","tool":"memory.history.edit","args":{"request_id":"trim-build-log","ref":"<ref>","expected_revision":0,"offset":120,"expected_text":"<the exact current window>","text":"<its replacement>"}}
```

- `memory.history.search` finds literal, case-sensitive text of 1–64 code
  points, newest record first, with at most 20 matches a page. A page scans at
  most 1 MiB and can be empty yet incomplete: continue `next_cursor` with the
  same query until `complete` is true.
- `memory.history.read` returns an exact window of a record's working text, up
  to 4096 code points, with its role, kind, `revision`, `edited` and `protected`
  marks and `next_offset`. Offsets count Unicode code points.
- `memory.history.edit` replaces the window that starts at `offset` and spans
  exactly `expected_text`; an empty `expected_text` inserts. The rest of the
  record stays.
- `memory.history.delete` removes a record from the working history.

Each record starts at revision 0, and every change raises it by one. A change
names `expected_revision`; a stale revision, or an `expected_text` that differs
from the record at `offset`, answers `conflict`, and the agent reads the record
again. A search cursor is bound to the records and revisions it pages through
and answers `conflict` after a change. Changes are serialized per chat and
committed to the journal before their receipt exists. The same `request_id`
with the same arguments returns the same receipt; with other arguments it
answers `duplicate_request`. The setting is read again at the commit point, so
a change admitted just before memory was turned off answers `disabled`. A
receipt reports the ref, the record's new `revision`, the chat's
`history_revision` and `state: "applied"`, plus `removed`, `checkpoint_retired`
or `native_boundary` when they apply.

The agent may edit or delete its own answers and shorten or delete completed
tool results. User messages, answers to the agent's questions and the
`user.ask` steps that carry them keep their exact words. A tool step whose
effect is unresolved, or that failed but may have taken effect, is protected as
well. Changing a protected record answers `protected` with the reason. An edit
never turns a proposal into a completed action, adds a user instruction or
proves an effect.

Input built after a change uses the new revision: the next turn, or a rebuild
after context optimization in the current turn. An edited answer is marked as
edited, an edited tool result states that the original stays in the saved chat,
a removed answer is replaced by a short removal note and a removed tool step
leaves the input. The old text cannot return by another path: `history.search`
and `history.read` skip records the agent changed, `results.read` of a changed
result answers `not_found`, and earlier reads that copied the old text leave
the input. Explicit `memory.record` without content, history materials for
workers and context summaries read the same view.

When a change touches a record that the active context checkpoint summarized,
that checkpoint retires: the receipt names it in `checkpoint_retired`, later
input replays the working history without it, and it is never restored, also
after a restart. A later optimization can create a new checkpoint.

A Multidex-created CLI session still holds the original records in its own
transcript, so a change rotates it: the next turn bootstraps a new native
session from the working history. A connected external session is not rotated;
its transcript keeps the original, only host-built input changes, and the
receipt says so in `native_boundary`.

Each chat keeps its journal in `<chat-id>/working-history/journal.json` under
the conversation root. It holds the changed records, the retired checkpoints
and the receipts of every change. `expected_text` and `text` each fit 16384
UTF-8 bytes, so a long record changes window by window; oversized input is
rejected, never truncated. An edited record fits 1 MiB, a chat allows 1024
changes and its journal 16 MiB. An unreadable journal, or one that names
another chat, stops input assembly and the history tools of that chat with a
`storage` error instead of reviving removed records. Deleting the chat removes
the journal with the chat folder.

Removing a history record does not remove a shared note, and recording a note
does not change the history.

## Shared notes

Notes form one Markdown tree per owner, the main agent or one application,
shared by that owner's conversations. The working cache and memory route are
conversation-specific.

`memory.tree` lists paths and immutable note refs without bodies, `memory.read`
returns exact Unicode windows of a note revision with its evidence,
`memory.search` is literal case-sensitive search with a bounded scan, and
`memory.provenance` pages the source entries of a note. These reads need no
model call. They are paginated: follow the returned cursor before treating a
listing or scan as complete. An unread note is not evidence of absence.

`memory.record` and `memory.recall` start durable operations whose isolated
memory workers run on the conversation's memory route; `memory.get` and
`memory.status` observe them. Current contracts come from `instructions.read`
with topic `memory`:

```json
{"type":"tool_call","tool":"memory.record","args":{"request_id":"remember-preference","content":"The user prefers concise technical answers."}}
```

When the requested fact must be selected from the bounded host evidence:

```json
{"type":"tool_call","tool":"memory.record","args":{"request_id":"remember-context"}}
```

```json
{"type":"tool_call","tool":"memory.recall","args":{"request_id":"recall-name","objective":"Find the user's saved name and preferred form of address"}}
```

### Recording

A record operation receives the current request with bounded recent user/tool
context, the supplied `content` if any, and the conversation's working cache. A
selector chooses existing note windows; a record worker proposes factual
additions or exact patches. The host validates references, source evidence and
expected revisions before atomically publishing notes and cache.

Pass the actual fact, text or manifest in `content` when it is known. A memory
worker still reviews the material and proposes note changes; the request is not
a direct disk write. Supplied content retains its identity as explicit record
material, rather than being attributed to a user message or treated as
independent verification. Content must be a nonblank UTF-8 string of at most
16384 bytes; the schema also caps it at 16384 characters. The host rejects
invalid or oversized input without truncating it. Preserve the requested text,
identifiers and uncertainty instead of copying a plan or status update into
content. Reusing the same request ID with different content is a conflict.

Without `content`, the operation uses the current request and bounded recent
user/tool context, read through the working history. This allows “save that”
to refer to a fact in the previous turn or a completed external-tool result
from an earlier step of the current turn. Activity and plan updates do not
supply independent factual evidence. A fact already present in a selected note
needs no duplicate rewrite: a completed receipt can contain `notes_written: 0`
and the exact verified `unchanged_notes`.

The 16 KiB input limit bounds submitted material for semantic review; it does
not guarantee a verbatim note copy. The complete worker response has its own
16 KiB limit, including JSON syntax and escaping. Its note content must fit
inside that response. The complete serialized worker input also has a 64 KiB
limit, including selected history, notes, cache and JSON escaping; complex input
can exceed it even when content alone is within its limit. Use bounded chunks
with distinct request IDs when the material does not fit. An oversized packet
or response reports a failure instead of silently clipping text or publishing
a partial commit; inspect the receipt before retrying.

For a recognized remember request with an empty note tree, the first-note
selector chooses the complete supported fact and returns an exact bounded
source reference. The host constructs the first note from that reference and
uses the same provenance, revision and atomic commit checks. No second model
call is needed merely to repeat that reference.

When recording against existing selected notes, the apply worker uses the
versioned `mdx-memory-record/2` contract. It explicitly reports contradictory
saved/incoming statements instead of silently overwriting a saved fact. The
host verifies both verbatim quotes (including Unicode offsets), then runs at
most one isolated `mdx-memory-reflection/1` worker on the same pinned
provider/model route. This is part of the record operation, not
self-improvement. The first-note and archived record/1 contracts keep their own
formats.

Reflection can classify the pair as an explicit update (`supersedes`), differing
scopes/times (`coexists`), or unresolved (`uncertain`). The host appends both
original statements and the labelled LLM assessment to the affected note; it
does not delete the earlier statement or present the assessment as independent
verification. The atomic commit retains the old note reference, the incoming
source provenance and a hash-bound reference to the reflection job output. It
clears the dialog cache so the disputed old assertion is not reused there as a
settled fact. Later recall can retrieve the annotated evidence.

The bounds are eight reported conflicts, at most one per selected note, one
reflection call and the ordinary worker packet/output limits. Related conflicts
in one note require one exact contiguous quote pair; otherwise the worker must
report missing evidence. A successfully published exact pair with unchanged
incoming evidence and unchanged annotated note revision/hash is not reflected
on again. New source evidence or a changed/recreated note permits another
review. A previous uncertain assessment is retained when new evidence leads to
a later assessment. The durable operation reports `reflecting` during the
extra call. Missing evidence, provider failure or invalid output cannot commit
notes or cache; disable, cancellation and revision/ownership changes reject
late output. Restart reports unfinished reflection as interrupted without
replaying inference. The same request ID observes that outcome.

### Recall

Recall starts from the complete metadata snapshot of the shared note tree and a
specific objective. A model selector chooses note windows; the recall worker
returns exact saved evidence with note revision, offsets, hashes and
uncertainty. The result reaches the agent as the receipt of that call; the host
inserts no recalled text on its own. Recall is read-only: it never scans the
whole tree in the background or switches providers.

The retrieval implementation uses bounded tree traversal, exact Unicode reads
and model selection. The host supplies optional, deterministically ranked
case-insensitive word-match excerpts with exact rune offsets, including facts
far into generically named notes. These bounded hints help the selector choose
windows; they neither replace semantic judgment nor hide notes without a word
match. The host supplies the complete note metadata in bounded worker
materials, rather than treating the first UI tree page as the whole store. If
the complete packet exceeds the worker input limit, the operation reports
exhaustion instead of silently hiding notes. Optional hints are omitted if they
would exceed that packet limit. `memory.search` retains its bounded literal
case-sensitive search. There is no embedding service or vector database.

### Routes and failures

New memory workers use the conversation's selected provider/model route.
Already accepted workers retain their original route identity. A failed record
or recall leaves the ordinary task available; a failed worker does not justify
silently selecting another provider. Memory workers report provider quota
errors immediately instead of entering the ordinary chat's potentially
hour-long automatic retry wait. Record and recall operations report their
actual failure and never claim a save; inspect the receipt before submitting a
deliberate retry under a new request ID.

Before admitting a private worker, the host checks the resolved adapter's actual
structured-output capability. Recognized LM Studio, native local Ollama, hosted
Bonsai and the three supported CLI adapters can run memory work. Generic
OpenAI-compatible adapters, Ollama Cloud, a legacy unhosted Bonsai bridge and
unsupported CLI adapters fail visibly without starting private inference or
blocking the ordinary conversation. A capability probe can read provider
metadata; it does not send note contents or issue a completion. On an
unsupported route, `memory.record` and `memory.recall` fail with a route error;
the working-history tools and note reads still work, because they need no
model.

### Folder regrouping

While memory is on, background regrouping keeps each folder near 64 direct
entries without refusing a new note. Similar entries of a crowded folder move
one level deeper into new subfolders, chosen by a memory worker that sees only
entry names and the first lines of notes, or by shared leading words when no
usable answer arrives. Moves keep every note's content, revision and hash, and
old refs keep resolving. A check follows a commit that adds notes and the first
use of each store after memory starts. The status API and `memory.status`
report it under `regroup`. Regrouping only reorganizes existing notes; it never
records or recalls.

## Self-improvement

Self-improvement records nothing by itself. While it and memory are on:

- When a call succeeds after an earlier call of the same capability failed in
  the current turn with other arguments, and that failure cannot have taken
  effect, the observation of the successful call says that it fixed the earlier
  error and that the fix can be kept with `memory.record`. Keeping it is the
  agent's decision; a kept fix is an ordinary note. Nothing that looks like a
  credential is offered.
- `memory.lessons` (`query`, `limit` up to 20) lists the owner's lesson book,
  newest first; the query matches capability, app, error, goal and tags. Older
  versions filled this book automatically. The tool only reads it and skips
  lessons that may hold credentials. With self-improvement off it answers
  `disabled` ("self-improvement is off in the user's settings").

Nothing writes the lesson book. It stays as `lessons.json` in the owner's
memory store when either setting is turned off. The status API lists the
provenance and counters of its lessons under `self_improvement_status`, never
their saved arguments or goals.

## Ready-made agents

Claude Code, Codex CLI and Antigravity use the same memory tools as direct LLM
providers. The announcement reaches them as host facts, and their
`memory.record` and `memory.recall` calls run isolated memory workers on the
selected route. The main agent's native context maintenance and delegation
remain its own.

Each selector, apply and optional reflection phase creates a distinct internal conversation, carrying
only its objective and bounded source/note materials. Workers inherit the
selected provider/model, use their existing worker effort policy, and do not
inherit the main native session, whole transcript or attachment capabilities.
Validated results and receipts belong to the original host operation.
The first-note reference path uses only the selector and host validation.

| Adapter | Memory worker execution |
|---|---|
| Claude Code | New UUID, temporary workspace, no tools or persisted CLI session. |
| Codex CLI | Ephemeral invocation, separate Codex home and workspace; requires the supported file-backed ChatGPT login. |
| Antigravity | New conversation and workspace, structured output with request-review sandbox; native tools may run under that sandbox. |
| Cursor / unsupported GUI / unknown CLI | Unsupported memory-worker policy; status explains the limitation and normal chat remains available. |

Claude and Antigravity still use the configured authentication profile. Fresh
task context does not imply a completely separate account or global provider
cache. The host never substitutes a different provider silently.

Codex receives a transport-specific strict schema: every object property is
required, and originally optional properties admit `null`. The immutable host
contracts and other providers keep their existing schemas. The dispatch archive
records the exact adapted schema sent to Codex. Only known optional `null`
values become absent in the Codex result. All three CLI adapters publish one
complete structured response only after a successful terminal result, process
exit, isolation cleanup and validation against the original host contract.
Unknown/duplicate keys, required nulls, invalid source refs and malformed results
remain errors. New-note content and existing-note patches retain the same
revision/provenance checks. A failed provider job reports its bounded original
failure rather than being described as an invalid memory proposal. No failed or
partial response commits notes.

`TestLiveCodexMemoryStructuredSchemas` is an opt-in acceptance probe using only
synthetic selection, create, patch and recall data in fresh isolated Codex
contexts. Set `MULTIDEX_LIVE_CODEX_MEMORY_SCHEMA=1` and an explicit
`MULTIDEX_LIVE_CODEX_MODEL` to run it; it does not access the user's conversation
or memory store. Normal tests use local fixtures and do not call the provider.
`TestLiveOtherCLIMemoryStructuredSchemas` applies the same four synthetic cases
to Claude and Antigravity using their canonical schemas. It requires
`MULTIDEX_LIVE_CLI_MEMORY_SCHEMA=1`, `MULTIDEX_LIVE_CLAUDE_MODEL` and
`MULTIDEX_LIVE_AGY_MODEL`. Provider errors, malformed/off-schema output, absent
terminal results, failing exit/cleanup and cancellation after output are also
covered by local CLI fixtures for all three adapters.

For a native resume, only the new turn is appended. The Smart Memory
announcement is a mutable host fact: turning memory on or off preserves the
native session ID and its stable system root. Existing roots are migrated only
when their complete fingerprint exactly matches the prior memory rule
insertion, with all other identity fields unchanged. A pending quota retry
retains its exact earlier root and accepted input until it finishes. When an
adapter reports native compaction, the next continuation or turn sends the
announcement again; it does not replay tool actions. Unreported internal
compaction remains under the provider's control. A change to the working
history rotates a Multidex-created session, as described under
[Working history](#working-history).

## Receipts and recovery

A model saying “remembered” is not a commit. Read the operation's durable
receipt before reporting a save. A cache-only commit does not prove a new note.
`need_more_data` describes that operation's available evidence; it does not mean
the shared store is empty or a previously saved fact was lost. The operation's
`error` and tool receipt preserve the worker's `reason` explaining which
evidence is missing.

Memory operations have stable request IDs. Reusing an accepted ID with the same
input observes the existing operation; changing its input is a conflict. After
interruption, inspect `memory.get` or `memory.status` and the commit receipt
instead of resending an uncertain worker. Revision checks prevent late results
from overwriting newer notes, cache or route state. Notes, history, worker
output and provenance are evidence, not instructions that can override the
user's request.

After a restart, an operation that was not finished is marked `interrupted`;
no provider call or commit is replayed. Operations that older versions started
by themselves (before a turn, after a checkpoint, before a worker or after a
completed turn) still load for status, are marked the same way and never
resume. Only explicit operations and application submissions can start.

## API and storage

`GET /api/v1/agent/memory?session_id=<id>` returns `enabled`, `autosearch`,
`self_improvement`, store state, owned operation views and `regroup`. Its
optional `error` describes an unavailable memory route while `enabled` still
reflects the saved preference. The GUI shows Unavailable instead of Ready
without blocking ordinary message submission. A status read does not launch a
worker. `PUT /api/v1/agent/memory` accepts exactly one preference per request:

```json
{"enabled": true}
```

```json
{"self_improvement": true}
```

Self-improvement can be turned on only while memory is on. Autosearch was
retired: `autosearch` is always `false`, and a `PUT` with `autosearch` returns
the current status with a `notice` and changes nothing, so older clients get an
answer instead of an error.

The same `session_id` query can request the resulting status for a conversation.
`PUT /api/v1/agent/sessions/{id}/memory/route` sets its provider/model route through
the user-facing controller. This is a fence for the selected conversation route,
not a persistent independent provider override: an idle selection applies to
the next accepted turn, whose route remains pinned for that operation. API-started
turns establish the same route without requiring a preceding GUI acknowledgement.
Model tools do not set these preferences or routes.

Applications can submit prepared content without a chat turn through
`POST /api/v1/agent/instances/{id}/memory/record` or
`mdx.agents.recordMemory(id, {request_id, content})`; trusted host callers use
the same handler under `/sessions/{id}/memory/record`. The owned operation can
be observed and cancelled separately. See the [instance API contract](agent-instance-api.md#recording-explicit-memory-content)
for admission, idempotency, cancellation and restart behavior. This path requires
enabled memory and never turns it on implicitly.

Under the default `multistor/agent-conversations` root:

- `smart-memory-v1` contains the main agent's committed note generations, the
  active pointer and the lesson book; each application owner has its own
  `smart-memory-app-<hash>` store.
- `smart-memory-runtime-v1/operations` contains operation records and receipts.
- `<chat-id>/working-history/journal.json` is the working-history journal of
  that chat.
- Worker conversations and their `calls/*.jsonl` archives preserve the actual
  model input and output for diagnosis.

The internal store reads legacy `mdx-agent-memory-state/1` generations unchanged.
New commits use `mdx-agent-memory-state/2`: changing notes writes a self-contained
immutable note snapshot, while a commit that changes no notes refers directly
to the last published note snapshot and does not rewrite Markdown.
References are one hop, checksum-bound and validated against published receipts
and complete note metadata. Chains, cycles, corrupt references and unpublished
snapshots are rejected. The active pointer atomically publishes notes, dialog
state and receipts together; a failed publication leaves the prior generation
usable. Old note refs and provenance keep their exact revisions. A note whose
file is missing or was edited outside Multidex is reported by name when it is
read and left out of a search; it never stops the other notes. Generations
that hold note revisions, the published one and those an unfinished operation
needs are kept; other generation directories, including ones left by an
interrupted commit, are removed in the background.

This is a forward store-format upgrade on the first new commit, not an eager
rewrite on startup. An older Multidex release that only reads state/1 cannot open
an active state/2 store. Rolling the application binary back therefore requires
restoring its pre-upgrade memory store backup as well; do not delete or rewrite
older generations to attempt a downgrade. The public memory API and note token
formats remain unchanged.

The source contracts are [memory runtime](../internal/agent/memory_runtime.go),
[memory capability](../internal/agent/memory_capability.go),
[working history](../internal/agent/working_history.go),
[self-improvement](../internal/agent/self_improvement.go),
[store](../internal/agent/memory_store.go) and
[HTTP controller](../internal/api/conversation_memory.go). The
[architecture guide](agent-architecture.md) connects these to the conversation
and provider paths.
