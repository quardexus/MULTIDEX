# Agent archive and diagnostic reads

> Historical baseline document for the agent before the rebuild. The current release has a working conversation archive with different paths and APIs. Use [current architecture and diagnostics](agent-architecture.md#profiles-editor-and-diagnostics): `/api/v1/agent/sessions/{id}/calls` and per-session `calls/*.jsonl`. The blob layout, V1/V2 tool syntax and `/archive` routes below describe the previous implementation, not today's contract.

Version 0.6.123 adds a durable supplement to conversation history.
It records the logical input supplied to each Multidex provider adapter and its
visible response. This includes foreground calls, context optimization, Smart
Memory record/recall, legacy icon requests, and explicit debug prompt runs.
It does not record hidden reasoning, provider credentials, HTTP headers, or the
coding agent's private native context. Logical adapter input is not a claim to
capture the exact HTTP request or the full native CLI resume state.

The ordinary session snapshot remains the source of chat history. Context
optimization changes its working projection, not the archive. API/CLI routing,
V1/V2 selection, and ordinary small tool-result bytes retain their contracts.

## Storage and limits

The host supplies `Deps.ArchiveDir`, normally `multistor/agent-archive`.
An empty directory setting disables this supplement for embedders and tests.

- `blobs/<sha256>.txt` holds immutable UTF-8 content. Repeated roots, messages,
  and outputs reuse their hashes instead of copying an entire growing context
  into every call record. One blob is limited to 32 MiB.
- `sessions/<sha256-session-id>/<call-id>.json` holds the call manifest. Call IDs
  include the start timestamp and a random suffix; listings return newest first.
  A manifest identifies the session, purpose, operation, provider, requested
  model setting, profile, input refs, output refs, finish reason, usage and error.
  An empty model setting means default/unresolved, not a measured model identity.
- The start manifest is durable before inference. The terminal manifest is
  replaced atomically after the provider returns. A process crash can leave
  `state: started`; that is not a completed call. Visible partial output is
  buffered and saved on return, including errors or cancellation. Its survival
  after a mid-call process crash is not promised. No per-token disk sync is used.

Reported usage retains unknown versus measured zero. Archive I/O errors do not
retry or change provider execution. They appear in diagnostic trace/logs and,
when the terminal manifest can be saved, `archive_error`. A missing manifest or
blob must not be interpreted as complete evidence. Shared blob references are
scoped to one installation; they are not filesystem paths or session permission
tokens. This first implementation does not automatically prune shared blobs.

## Large tool observations

An observation exceeding the inline result limit is stored as its complete JSON
envelope before a short receipt enters the conversation. The receipt preserves
the original `ok`, error and uncertain-execution status. It includes
`archive_ref`, `original_bytes` and `truncated`, or an explicit `archive_error`
when persistence failed. A successful action is not relabeled failed just
because its response was large. The receipt says not to repeat the original
action to recover omitted output.

V2 reads the immutable value through the existing tools:

```json
{"tool":"history.read","args":{"ref":"blob-<sha256>","offset":0,"limit":2000}}
```

```json
{"tool":"history.search","args":{"ref":"blob-<sha256>","query":"literal text","offset":0,"limit":5}}
```

Read windows are at most 4,000 Unicode characters. Searches return up to eight
matches and scan a bounded portion per request. Follow `next_offset` while
`more` is true, including after an empty search page. Plain history refs retain
their existing behavior. Saved or seeded receipts keep the same blob refs after
restart. V1 retains its old tool catalog; its oversized observations are still
available through the diagnostic archive.

## Debug API

These read-only routes use the existing debug-port identity guard.

| Route | Result |
|---|---|
| `GET /api/v1/debug/agent/archive/{session-id}?limit=16&cursor=...` | Newest call manifests, excluding the input message index; maximum 32 per page. Follow `next_cursor` while `more` is true. Start a fresh listing to observe newly admitted calls. |
| `GET /api/v1/debug/agent/archive/{session-id}/{call-id}?offset=0&limit=16` | Call metadata and a window of message refs; maximum 64 refs. `next_offset`, `total_messages` and `more` describe the remaining index. |
| `GET /api/v1/debug/agent/archive-blob/{blob-ref}?offset=0&limit=2000` | A Unicode text window, at most 4,000 characters, with `next_offset` and `more`. |

Explicit prompt experiments use the diagnostic session ID `debug`. Smart Memory
calls retain their actual conversation ID and memory operation ID. Reads do not
run a model, open an application, or replace chat context.

Since 0.6.131, `GET /api/v1/debug/agent/sessions/{id}`, `GET /api/v1/debug/agent/transcript/{id}`
and the UI Context log read a conversation as observers: they do not refresh
its idle timer, so a diagnostic read cannot move the chat in the history list,
keep an idle session resident, or cause a later eviction to rewrite an
untouched snapshot. Opening a chat through `GET /api/v1/agent/sessions/{id}` is
genuine use and still refreshes the timer. `GET /api/v1/debug/agent/sessions` lists
conversations in the same order as the UI history: last activity, then
creation time, then ID.

The existing UI-action endpoint also accepts a bounded read of the shell's
memory panel:

```json
{"window_id":"<observed-live-window>","scope":"shell","action":"query","args":{"selector":"#agentMemory"}}
```

Queries allow `#agentMemory`, `#agentMemoryBody`, `#agentMemoryEnabled`, and,
since 0.6.126, `#agentMessages`. Omit `module`; shell scope does not call
`app.open`. Use the usual accepted action ID and result polling. Results
include existence, own/ancestor/effective visibility, checkbox state, spinner
count, bounded text with a truncation flag, and scroll geometry. Unknown
visibility is explicit. Explicit bounded shell scrolling is documented in
[Shell UI diagnostics](debug-ui.md). Module actions retain their previous schema.

Since 0.6.127, `PUT /api/v1/debug/agent/providers` exposes the same provider upsert
operation as the native administration API, with the existing debug instance
identity checks. This permits an external management client to update one
instance's provider without reprovisioning other instances. Read the provider
first and preserve its ID and unrelated fields; omitted secrets retain the
native handler's existing preservation behavior. A zero `timeout_seconds`
removes its configured inference deadline. This changes only the target
instance's local configuration.

Source tests and a diagnostic API do not prove that a particular model can use
memory correctly. Record semantic success, actual notes, recall results, and
foreground claims separately in live tests.
