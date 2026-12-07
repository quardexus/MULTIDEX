# Smart Memory

Smart Memory stores selected facts in a shared Markdown note tree so another
conversation can use them. It is separate from saved chat history, the current
model context and the provider-call archive.

## User controls

Memory is optional and off by default. Enabling it permits background recording,
explicit memory operations and retrieval. Only the user's preference control
enables memory; the model cannot enable it with a tool.

The `autosearch` checkbox inside the expanded Smart Memory panel controls automatic lookup of
saved notes for answers. It is a separate persisted preference for the instance,
defaulting to off. It takes effect only while memory itself is enabled. An
explicit saved choice survives restart; enabling recording does not enable autosearch.

| Memory | autosearch | Behavior |
|---|---|---|
| Off | Either | No memory recording or retrieval. Existing notes remain saved. |
| On | On | Record completed turns and automatically retrieve relevant notes. Explicit memory requests remain available. |
| On | Off | Continue recording. Do not automatically retrieve notes; explicit user-requested recall remains available. |

Automatic retrieval runs before the first model answer in each ordinary turn,
including the first turn of a new conversation. In `tools/8` it also runs after
activating a context checkpoint when the retained evidence no longer matches the
current goal, enabled epoch or published note revision, and before admitting a public worker. The
earlier `tools/2` host supports before-turn recall and completed-turn recording.
Explicit-only historical modes keep their own pinned tool surface.

While automatic recall blocks the active turn, its snapshot reports
`live.phase: "memory"`. The GUI labels that work "Context optimization…"
("Оптимизация контекста…" in Russian), including recall after compaction and
before a worker starts. An active durable `memory.record` or `memory.recall`
tool intent uses the same label. Ordinary memory reads keep the normal tool
status. Queued workers and Stop retain their own statuses; completion,
cancellation and disabled autosearch restore the parent turn's status.
Background recording does not relabel a subsequent active turn.

Disabling autosearch suppresses all host automatic recall hooks, not just the
new-conversation hook. It does not erase evidence already present in saved
conversation history or undo a completed memory operation. In-flight automatic
recall is cancelled; re-enabling autosearch does not revive that accepted job.
Disabling memory cancels accepted recording and recall workers, prevents late
commits, and leaves stored notes, ordinary history and context optimization
intact. With memory off, ready-agent input, native resume and tool flow are
unchanged; no memory context, worker or store initialization is added.

## Recording and recall

After a turn is durably completed, the host schedules bounded background work.
The record operation receives an unprocessed source window, recent relevant
user/tool context and the conversation's working cache. A selector chooses
existing note windows; a record worker proposes factual additions or exact
patches. The host validates references, source evidence and expected revisions
before atomically publishing notes, cache and source cursor.

When recording against existing selected notes, the apply worker uses the
versioned `mdx-memory-record/2` contract. It explicitly reports contradictory
saved/incoming statements instead of silently overwriting a saved fact. The
host verifies both verbatim quotes (including Unicode offsets), then runs at
most one isolated `mdx-memory-reflection/1` worker on the same pinned
provider/model route. This is part of the record operation, not the separate
self-improvement lesson setting. The first-note and archived record/1 contracts
remain unchanged. Recall itself remains read-only; no background scan of the
entire note tree or provider switch is introduced.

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
notes/cache/cursor; disable, cancellation and revision/ownership changes reject
late output. Restart reports unfinished reflection as interrupted without
replaying inference. The same request ID observes that outcome.

For a recognized explicit remember request with an empty note tree, the
first-note selector chooses the complete supported fact and returns an exact
bounded source reference. The host constructs the
first note from that reference and uses the same provenance, revision and atomic
commit checks. No second model call is needed merely to repeat that reference.
Skipping temporary chatter still advances only the verified background cursor;
it does not claim a note was saved.

An explicit `memory.record` can carry prepared `content`: the actual fact,
text or manifest requested for saving. When the material is already known,
pass it explicitly. A memory worker still reviews the material and proposes
note changes; the request is not a direct disk write. Supplied content retains
its identity as explicit record material, rather than being attributed to a
user message or treated as independent verification.

Without `content`, the operation uses the current request and bounded recent
user/tool context. This allows “save that” to refer to a fact in the previous
turn or a completed external-tool result from an earlier step of the current
turn. Activity and plan updates do not supply independent factual evidence.
Explicit recording does not consume the background source cursor. A fact
already present in a selected note needs no duplicate rewrite: a completed
receipt can contain `notes_written: 0` and the exact verified `unchanged_notes`.

Recall starts from the complete metadata snapshot of the shared note tree and
an explicit objective. A model selector chooses note windows; the recall worker returns exact saved evidence
with note revision, offsets and hashes. The host adds successful automatic
recall to the actual parent or worker input and its saved context evidence.
It does not merely tell the model that memory exists.

The retrieval implementation uses bounded tree traversal, exact Unicode reads
and model selection. The host supplies optional, deterministically ranked
case-insensitive word-match excerpts with exact rune offsets, including facts
far into generically named notes. These bounded hints help the selector choose
windows; they neither replace semantic judgment nor hide notes without a word
match. The host supplies the complete note metadata in bounded
worker materials, rather than treating the first UI tree page as the whole
store. If the complete packet exceeds the worker input limit, the operation
reports exhaustion instead of silently hiding notes. Optional hints are omitted
if they would exceed that packet limit. `memory.search` retains its existing
bounded literal case-sensitive search. There is no embedding service or vector
database. Manual tree/search reads remain paginated: follow the returned cursor
before treating the listing or scan as complete. An unread note is not evidence
of absence.

Notes are shared across conversations of the same owner; application-owned
agents have their own memory namespace. Working cache, source cursor and route
are conversation-specific. New memory workers use the dialogue's selected
provider/model route. Already accepted workers retain their original route
identity. Optional recall failure leaves the ordinary task available; a failed
worker does not justify silently selecting another provider.

Automatic recall has one 60-second budget for the complete operation, including
selection, apply and engine queue waits. At the deadline the host cancels only
that lookup, rejects late output and continues the parent without new evidence.
A previously published receipt remains authoritative if publication raced with
the deadline. Stop and preference changes retain their normal cancellation
behavior. Memory workers report provider quota errors immediately instead of
entering the ordinary chat's potentially hour-long automatic retry wait. Explicit
record and recall operations report their actual failure and never claim a save;
inspect the receipt before submitting a deliberate retry under a new request ID.

Before admitting a private worker, the host checks the resolved adapter's actual
structured-output capability. Recognized LM Studio, native local Ollama, hosted
Bonsai and the three supported CLI adapters can run memory work. Generic
OpenAI-compatible adapters, Ollama Cloud, a legacy unhosted Bonsai bridge and
unsupported CLI adapters fail visibly without starting private inference or
blocking the ordinary conversation. A capability probe can read provider
metadata; it does not send note contents or issue a completion.

## Ready-made agents

Claude Code, Codex CLI and Antigravity use the same optional host-memory flow
as direct LLM providers. With memory on, completed turns can be recorded; with
Autosearch on, recall completes before the main dispatch. With Autosearch off,
recording continues and explicit user-requested recall remains available.
The main agent's native context maintenance and delegation remain its own.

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
partial response advances the memory cursor or commits notes.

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

For a native resume, only the new turn and its current verified evidence are
appended. Memory availability, rules and Autosearch preferences are mutable host
facts; changing them preserves the native session ID and its stable system root.
Turning memory off sends one disabling note to a previously enabled context;
a session that starts with memory off receives no memory input. Existing roots
are migrated only when their complete fingerprint exactly matches the prior
memory rule insertion, with all other identity fields unchanged. A pending quota
retry retains its exact earlier root and accepted input until it finishes.
When an adapter reports native
compaction inside a turn, the next continuation restores the exact recalled
evidence and its status; it does not launch another lookup or replay tool actions.
Unreported internal compaction remains under the provider's control.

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
from overwriting newer notes, cache or route state. Notes and provenance are
evidence, not instructions that can override the user's request.

## API and storage

`GET /api/v1/agent/memory?session_id=<id>` returns `enabled`, `autosearch`, store
state and owned operation views. Its optional `error` describes an unavailable
memory route while `enabled` still reflects the saved preference. The GUI shows
Unavailable instead of Ready without blocking ordinary message submission.
A status read does not launch a worker.
`PUT /api/v1/agent/memory` accepts exactly one preference per request:

```json
{"enabled": true}
```

```json
{"autosearch": false}
```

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

Current tool contracts come from `instructions.read` with topic `memory`, not
the old fenced `qbox-tool` protocol. The common operations are:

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

In current `tools/8`, `memory.record` requires `request_id` and accepts optional
`content`. Content must be a nonblank UTF-8 string of at most 16384 bytes; the
schema also caps it at 16384 characters. The host rejects invalid or oversized
input without truncating it. Preserve the requested text, identifiers and
uncertainty instead of copying a plan or status update into content. Omitting
content retains the bounded host-history path. Reusing the same request ID with
different content is a conflict. Historical `tools/7` keeps its request-ID-only
contract and pinned instructions.

The 16 KiB input limit bounds submitted material for semantic review; it does
not guarantee a verbatim note copy. The complete worker response has its own
16 KiB limit, including JSON syntax and escaping. Its note content must fit
inside that response. The complete serialized worker input also has a 64 KiB
limit, including selected history, notes, cache and JSON escaping; complex input
can exceed it even when content alone is within its limit. Use bounded chunks
with distinct request IDs when the material does not fit. An oversized packet
or response reports a failure instead of silently clipping text or publishing
a partial commit; inspect the receipt before retrying.

Read-only tools include `memory.status`, `memory.get`, `memory.tree`,
`memory.read`, `memory.search` and `memory.provenance`, with bounded contracts
supplied by the current instruction topic.

Under the default `multistor/agent-conversations` root:

- `smart-memory-v1` contains committed note generations and the active pointer.
- `smart-memory-runtime-v1/operations` contains operation records and receipts.
- Worker conversations and their `calls/*.jsonl` archives preserve the actual
  model input and output for diagnosis.

The internal store reads legacy `mdx-agent-memory-state/1` generations unchanged.
New commits use `mdx-agent-memory-state/2`: changing notes writes a self-contained
immutable note snapshot, while a cache, route or cursor-only commit refers
directly to the last published note snapshot and does not rewrite Markdown.
References are one hop, checksum-bound and validated against published receipts
and complete note metadata. Chains, cycles, corrupt references and unpublished
snapshots are rejected. The active pointer still atomically publishes notes,
cache, cursor and receipts together; a failed publication leaves the prior
generation usable. Old note refs and provenance keep their exact revisions.
There is no generation garbage collection: referenced and older generations
are retained, including legacy snapshots.

This is a forward store-format upgrade on the first new commit, not an eager
rewrite on startup. An older Multidex release that only reads state/1 cannot open
an active state/2 store. Rolling the application binary back therefore requires
restoring its pre-upgrade memory store backup as well; do not delete or rewrite
older generations to attempt a downgrade. The public memory API and note token
formats remain unchanged.

The source contracts are [memory runtime](../internal/agent/memory_runtime.go),
[automatic hooks](../internal/agent/memory_automatic.go),
[store](../internal/agent/memory_store.go) and
[HTTP controller](../internal/api/conversation_memory.go). The
[architecture guide](agent-architecture.md) connects these to the conversation
and provider paths.
