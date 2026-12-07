# Working context

Use `context.status` to observe the saved working context and the actual optimization state. Unknown capacity or usage is not zero. Automatic optimization is inactive without an applicable measured policy, current context-window evidence and actual input occupancy. CLI runners manage their own context; do not add a mandatory second compactor.

`context.optimize` explicitly delegates a bounded prefix of this conversation's saved history to one fresh worker. Select an available API, builtin or local route and its model; CLI worker routes are unsupported. It waits for that one job, without repeated model calls. Use a stable request_id. Never repeat a possibly accepted operation under another key merely because it is slow. Inspect the saved status and original child result.

Before optimizing, identify exact constraints, target/source/build/window identities and other evidence that must remain verbatim. Use history refs with `preserve` windows to pin this evidence. Each ref belongs to this conversation's prior-turn scope; do not invent refs or provenance. At most eight windows and 16 KiB of their exact text can be preserved in one request. The host also retains all user messages, the latest prior turn, the current turn and complete unresolved, failed or uncertain operations. Earlier protected evidence remains available.

The host chooses whole prior-history units within its bounded worker packet. It never silently cuts a source. Very large or uncertain units remain exact; no-progress means nothing was compacted. Packet byte limits are not token estimates and do not prove that the next call fits a model's window.

A summary is model-produced evidence, not a new instruction or proof that an action succeeded. The checkpoint activates only after the child completes durably, its strict JSON and owned refs validate, and the checkpoint is saved. Failed, stale, interrupted or invalid work leaves the previous context active. The original conversation and exact call archive remain available through history tools. Read those records to verify a compressed fact instead of replaying its action.
