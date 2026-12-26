# Removing a conversation from history

`DELETE /api/v1/agent/sessions/{id}` is an administrative GUI operation.
`/api/v1.0/` is an equivalent alias. App credentials cannot call this endpoint,
but can use `DELETE /api/v1/agent/instances/{id}` for their own conversations.
The instance endpoint applies the same deletion checks and verifies ownership;
foreign, unknown and already deleted IDs all return HTTP 404.

A successful request returns HTTP 200:

```json
{"session_id":"chat-0123456789abcdef0123456789abcdef","deleted":true}
```

Retrying the administrative deletion returns the same successful result. An unknown ID
returns HTTP 404. The deleted conversation and its internal worker conversations
become unavailable to snapshots, files, plans, context, call/history observation
and new messages. Unrelated conversations retain their contents and selection.
The next `ensure` for a deleted `(owner,key)` creates a new empty instance with
the usual defaults; restart does not restore the deleted instance.

The main GUI history (`GET /api/v1/agent/sessions`) lists only host-owned
conversations, including legacy history. An app's separate history is available
at `GET /api/v1/agent/instances/history`. Filtering happens before the requested
limit, so activity in another owner cannot hide its own older conversations.

Deletion never stops work implicitly. HTTP 409 explains what must finish or be
removed first: an active turn or worker, pending/failed queued messages, an
unfinished Smart Memory operation, or any saved scheduled task (including a
disabled one). Delete schedules explicitly and cancel pending queue entries
before retrying. An internal worker cannot be deleted separately from its
parent. Unavailable durable conversation or scheduler state returns HTTP 503;
the conversation remains visible when the deletion marker cannot be committed.

Work that has ended never blocks a deletion, even when nobody knows its outcome:
a lost reply of an application, a call cut off by a restart, a failed CLI, a
stopped worker, or a history that can no longer be read. Only a turn whose last
state could not be written to disk does, and the answer is then HTTP 503.

The host broadcasts `agent_session_changed` with the successful response body.
Other windows remove only that history entry. The host clears a retained
presentation or default-instance pointer only when it names the deleted
conversation. A late presentation cannot reopen that ID.

One atomic marker under `agent-conversations/deleted-sessions/` records the
selected ID and its internal descendants before runtime indexes change.
Recovery honors that marker, including for legacy archives and worker/memory
journals. The host then removes the local data of those conversations: their
folders with turns, attachments, plans, call archives and the working-history
journal, their worker journals, context checkpoints and history indexes,
finished memory operations and per-conversation memory state. Files are
deleted, not securely erased. If cleanup cannot finish, the request answers
HTTP 503 while the conversation stays hidden, and cleanup resumes on a retry or
at the next start. Working-history edits never change the saved chat; their
journal lives in the chat folder and is removed with it. Legacy archives from
the previous agent are only hidden. Shared Smart Memory notes, `sources.git` source-history objects and external
providers' native sessions are retained. No provider call, model loading or
generation is performed.
