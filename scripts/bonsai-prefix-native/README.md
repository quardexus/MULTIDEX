# WaveCut static prefix state

A native crash after any reported prompt evaluation, decode or token event
ends the provider call with an explicit error. The host still recovers the
worker and reloads cached weights for a future call, but does not silently
repeat completed work. A failure before evaluation retains the one automatic
retry, including rejected prefix-state recovery. No final usage is inferred
from an interrupted progress count.

The post-Stop replacement barrier evaluates the authoritative prompt once and
strictly drains the abandoned native reader. A single-use receipt, local to that
`generateOnce` invocation and bound to its loaded engine, lets the visible
completion reuse this clean state. A bypass without that receipt still clears
and prefills normally. A failed barrier or queue drain never issues a receipt.
This avoids a second full prefill; a hybrid model may still re-evaluate the short
tail after its last context checkpoint. `replacementPrefill` and
`replacementPrefillMs` identify this work, and `totalMs` includes it.

Final hosted usage includes the complete input, including native reused tokens.
`cache_read_tokens` excludes prefixes built during this request and the clean
replacement prefill; those are counted in `uncached_input_tokens`. Conversion
requires agreeing, validated final native counters; live progress is never used
to invent final usage. Qualified JSPI decode progress now keeps the full prompt
size, consistent with the preceding prefill events.

The built-in Q1/Q2 provider caches only host-owned initial instructions. A named snapshot contains the full llama.cpp sequence state, including both attention KV and recurrent Qwen3.5 state. It does not contain the user packet or generated conversation tail. The native server's general prompt RAM cache is disabled when this API is used.

In addition, a request that completes normally leaves its own dialog in the single native slot (never in a snapshot or on disk). The next request continues it only for the same owner, task kind, configuration, engine epoch and loaded engine, with no bypass/uncached retry, the same tools and an unchanged list of earlier messages; llama.cpp then reuses the longest common token prefix, rewinding hybrid layers to its context checkpoints near the previous prompt end. Anything else, including a call without a policy, clears the slot first and uses the static snapshot path.

| Task identity | Reusable initial system | Fresh suffix |
| --- | --- | --- |
| `agent` | Configured system/tool policy, before ordinary Smart Memory status is appended | Memory status, session history, user message |
| `memory_select` | Worker policy, objective, constraints, success criteria, schema contract | Request ID and candidate materials |
| `memory_first_note_select` | First-note selector policy and schema contract | Request ID, source refs and materials |
| `memory_recall` | Recall/apply worker policy and schema contract | Request ID, current question and selected memory evidence |
| `memory_record` | Record worker policy and schema contract | Request ID, conversation and existing memory contents |
| `memory_first_note_record` | First-note record policy and schema contract | Request ID, selected source ref and evidence |

Memory projection happens only at built-in inference dispatch. Canonical durable `worker/1` packets, job hashes, child turns and exact structured-output validation remain unchanged. The provider archive records the actual projected request. Native schema, tools-disabled and no-thinking constraints still apply. A source-ref-dependent schema produces its own cache identity.

## Identity and boundaries

The host identifies the exact initial system text, task kind, configuration hash, profile and owner hash. The runtime adds the model variant/id, verified shard paths/sizes/SHA-256 (which also pin the GGUF tokenizer), actual chat template, rendered prefix and token IDs, schema/tool/template options, native build metadata, backend/context/batch/KV types, and a hash of the reviewed native contract plus the JS runtime/patch source.

Native `plan` renders an independent system-only probe through the real template and compares it with the full request. It tokenizes both and leaves one conservative boundary token for fresh decoding. A changing/template-transformed prefix fails open to clean prefill. No independently guessed tokenization is trusted.

Only static sequence bytes are named and persisted. Session owner and engine epoch fence the live mutable context (the live dialog identity is a set of in-memory digests); they intentionally do not invalidate an identical static snapshot after a restart. The existing installation-specific engine WebView2 profile and fixed loopback origin provide the storage namespace. Separate browser/OS profiles cannot share the database.

## Native dialog park

The same `prefix_state` action also parks a finished dialog. `park` (no files) copies the one idle text slot without changing it: the decoded tokens (a finished generation never decodes its last sampled token), the full sequence state (attention plus recurrent) and the context checkpoint with the most tokens inside that dialog (recurrent part only). One native budget of 768 MiB covers the state plus its checkpoint; it is checked before anything is copied. A state above it fails with `prefix park exceeds size budget`, and a checkpoint that does not fit beside the state is left out (`checkpoint: null`). It returns `tokens`, `bytes` and `checkpoint` (`{pos_min, pos_max, n_tokens, bytes}` or `null`) with the files `[state]` or `[state, checkpoint]`; an empty slot fails with `prefix park has no dialog`. `restore` accepts one file, or two with a `checkpoint` `{pos_min, pos_max, n_tokens}` (`null` means none), within the same 768 MiB for both. It loads the checkpoint into the cleared sequence first, which proves its format, then the full state, checks the positions against the tokens and moves the checkpoint into the slot. A continuation that extends the dialog reuses all parked tokens; one that edits the parked tail rewinds the hybrid model to the checkpoint instead of re-prefilling the whole prompt. Any rejected restore, including a malformed request, leaves the slot empty.

The 4 GiB wasm64 heap holds a parked dialog at most twice during either direction: the state moves into the response, the checkpoint is copied once, the glue sizes a response before writing it once into an exactly reserved buffer, and a request's raw fields are read with one copy. A park or restore of S+C bytes therefore peaks at 2(S+C) above the heap it starts from: at most 1536 MiB at the budget, next to the slot's own checkpoints (about 150 MiB each for Bonsai 2) and the rest of the heap. The native layer keeps no copy beyond the next call. JS copies a response out synchronously, and the next call releases any transfer buffer above 64 MiB (the output, and an input far larger than the new request) before it allocates. Only the slot keeps its own checkpoints; the caller owns parked bytes. `plan` reports the native patch identity `wavecut-static-prefix-native/2`, so static snapshots persisted by the previous native build are never reused.

## Storage and recovery

Bonsai 2 is hybrid: a snapshot is about 150 MiB of recurrent state plus about 18 KiB per token (163 and 170 MB for 339/704-token memory prefixes, about 181 MB for a 1,300-token agent prefix, about 230 MB for a 4,000-token custom flow system). Static system snapshots are long-lived and are kept on disk: once a dialog continues live, the current run no longer needs its static snapshot in RAM, so a restore reads it from disk. RAM keeps static snapshots only when the disk cannot (unavailable or failed storage): up to three within 640 MiB, least recently used, the most recently used agent snapshot evicted last. RAM instead parks this run's private dialogs. Before another task (another dialog, a memory task, a call without a policy) clears the single slot, the runtime parks the finished agent dialog in it with the native `park` op: its tokens, full state and last checkpoint, about 300 MiB plus 18 KiB per token. When the same owner continues that dialog with the same kind, configuration, epoch, engine and tools and an unchanged earlier history, the runtime restores it (status `parked`) and prefills only what follows; any other change drops the parked copy and uses the static path. Each parked dialog is at most 768 MiB (the native cap on state plus checkpoint, about 26 to 35 thousand tokens; when only the checkpoint does not fit, the state is parked without it), and parked dialogs share 1536 MiB, least recently parked first; the dialog being restored never counts against that budget. A larger dialog is not parked and continues through the static path. They never leave the worker's memory. Unloading the model, which is also the first step of loading another one, releases the RAM records (their keys include the weights), and a request that sees another loaded engine releases whatever an unload left behind. IndexedDB `multidex-kv-prefix-v1` (schema version 2) stores blobs in `derived-prefixes` and their size/creation/last-use metadata in `derived-prefix-meta`; lookups and eviction read only metadata, never blobs, and a disk restore records its use. It holds up to sixteen records / 2 GiB (one hybrid snapshot per task kind and flow), evicting the least recently used first and pruning records unused for thirty days when writing. The version 1 store kept no metadata and its keys belonged to an older runtime revision, so the upgrade drops it. Native `save` caps a single snapshot at 512 MiB. Opening the database and metadata operations are bounded at 1.5 seconds; blob reads and writes add one second per 16 MiB (about 12 seconds for 181 MB). Unavailable or slow storage leaves clean generation/live-prefix execution available and is reported as `persistenceUnavailable`. A snapshot too large to save is not retained for later calls.

The normal state flow is `live continuation (same dialog) OR park the finished agent dialog -> (restore this owner's parked dialog OR clear -> plan -> disk/memory restore OR static prefill/save) -> dynamic prefill -> generation -> keep the completed dialog live for its owner`. An aborted or failed request forgets its live dialog; a failed one clears the slot. Static decoding is split at physical ubatch boundaries, so cancellation is checked between native calls. A cancelled call cannot publish partial state. The existing native reader drain/worker replacement barrier handles in-flight cancellation before another generation enters.

Recovery is `invalid envelope/checksum/native state -> normal Prefill event -> atomic tombstone -> clear native slot -> one uncached generation`. There is no Clear cache button or cache error message. If the native instance cannot clear, the host replaces it and binds one clean attempt to the current epoch. Even the metadata-only profile permits that attempt because output generation has not started. `PREFIX_CACHE_UNCACHED_FAILED` prevents a third native/host retry. Only failure of the clean generation is surfaced.

Quarantine replaces only the exact derived record with a tombstone; no model-cache API, weight shard or Smart Memory operation is used. A successful transaction makes cleanup durable. If storage refuses the transaction, a live-worker ban still prevents reuse; a later worker may revalidate those bytes and fail open again. The next healthy request rebuilds a tombstoned entry lazily. Busy native slots are not reset or classified as corruption.

## Reproduce the native artifact

`contract.json` pins both upstream revisions, normalized base patch, prefix patch, Bonsai 2 patch, resulting source hashes, Emscripten 6.0.10, its exact emsdk/release revisions and compiler/linker/optimizer hashes, CMake 3.31.8, Ninja 1.12.1, Dawn archive, and final JS/WASM byte hashes. The base patch fixes the vendor patch's duplicated `llama.cpp/llama.cpp` paths deterministically. Builds normalize source paths with `-ffile-prefix-map` and the llama build number/commit. This API uses the existing `cmpl_req` binary glue envelope; no generated glue ABI changes are required. `prefix.patch` also changes the C++ glue buffers and `wllama_malloc` (sizing pass, by-reference serialization, single-copy raw reads, transfer buffer release), not the wire format. [Bonsai 2 support and qualification](BONSAI2.md) describe the additional PQ2, Hadamard and BF16 paths.

Emscripten 4.0.20 is deliberately rejected: its LLVM WebAssembly exception lowering can vary generated bytes with pointer addresses ([LLVM #204883](https://github.com/llvm/llvm-project/issues/204883)). The pinned 6.0.10 toolchain includes the deterministic map-iteration fix ([LLVM #205184](https://github.com/llvm/llvm-project/pull/205184)). Both the JS loader and WASM are replaced as one qualified pair; the native fixture test also installs that pair into its served vendor ESM instead of silently using an older embedded loader.

Install and activate emsdk tag `6.0.10` (commit `a2b92777574c2feda07994cd4f1079a3dfc151f8`, release `666337b525e673e769121856d175f6f52b8ead64`). From the repository root, supply installed pinned tool paths:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-bonsai-prefix-native.ps1 `
  -EmsdkRoot C:/toolchain/emsdk `
  -CMake C:/toolchain/cmake/bin/cmake.exe `
  -Ninja C:/toolchain/ninja/ninja.exe
```

The default source and output trees are ignored `.release-deps/kv-native-toolchain/wllama` and `.release-deps/bonsai-prefix-native`. An existing reviewed checkout requires `-PreparedSource`; a fresh checkout applies the six tracked patches in order: base, prefix, Bonsai 2, FP32 KV, PTQ1_0 (Bonsai 2.5) and the GPU wait ceiling. Each SDK uses its own `build-prefix-<emscripten-version>-wasm64` directory, so cached compilers and objects from an older toolchain cannot be reused. The wasm64, pthread and exception ABI flags are supplied before CMake's compiler probes, which prevents implicit wasm32 libraries from entering a wasm64 link. `-WriteContract` is for intentionally reviewing/repinning a source/toolchain change, not ordinary release builds. Without it, any patch/source/toolchain/binary drift fails the build. Native compilation can take several minutes.

The initial 2026-09-22 prefix qualification, before the Bonsai 2 overlay, built the reviewed source and two patches in independent fresh source/build/output trees (`prefix-sdk6-a` and `prefix-sdk6-b`). Both produced byte-identical JS (139,049 bytes) and WASM (7,999,989 bytes). The independently generated contracts were also byte-identical; a subsequent ordinary build of the second tree passed the first contract without `-WriteContract`. The current three-patch artifact has its own hashes and qualification in `contract.json` and `bonsai2-qualification.json`. The 2026-09-26 dialog park revision (only `prefix.patch` changed) was repinned with `-WriteContract` in the prepared tree, then rebuilt cold from a fresh pinned checkout with the three tracked patches; that build passed the contract without `-WriteContract`, with byte-identical JS (139,049 bytes, unchanged) and WASM (8,042,158 bytes).

The 2026-09-27 WebGPU queue revision was rebuilt in a second pinned source tree
by replaying the tracked patches, without `-WriteContract`. Both trees produced
the same JS (139,049 bytes) and WASM (8,042,264 bytes). The native queue regression
compiles the actual admission functions against a deterministic slow queue (with
`BONSAI_NATIVE_SOURCE_ROOT=<prepared tree>`) and checks ordered completion of a
graph longer than the watchdog and propagation of a real queue failure.
`gpu-wait.patch` (2026-12-12), applied last, raises the WebGPU wait ceiling
from 30 seconds to 10 minutes. The first graph also waits for the WGSL pipeline
compiles, and on a busy Intel iGPU one Bonsai 2.5 PTQ1 load aborted with
`(ABORT)` after 30 s. A wait past the ceiling still aborts; the abort message
and the native report (`wait timeout = 600000 ms`) name the new limit. A fresh
pinned clone with the six patches, built without `-WriteContract`, matched the
contract: the same JS (139,213 bytes, unchanged) and WASM (8,068,322 bytes).
Current full-model and numerical measurements are recorded separately in
`queue-qualification-0.7.23.json`; `bonsai2-qualification.json` retains the older
measurements and their original native identities.

`scripts/builtin-engine.js` verifies and installs these native bytes after the existing load-error, cache-only and structured-output patches. It replaces the embedded Emscripten literal, native provenance size/hash, worker and parent content hashes, and the WASM before creating the Go embed ZIP. Missing/unqualified native assets fail embedding with an actionable build command. No network lookup or model download is added to runtime generation.

## Validation and measurements

```powershell
go test ./internal/agent ./internal/inference -count=1 -timeout 2m
python scripts/bonsai-prefix-native-fixture.py --llama .release-deps/kv-native-toolchain/wllama/llama.cpp --output .release-deps/prefix-fixtures
```

The fixture generator needs NumPy and the pinned source's `gguf-py`. Optional
browser and native regressions use Playwright and installed Chrome (`KV_BROWSER_TEST=1`,
`KV_NATIVE_TEST=1`, `KV_NATIVE_BACKEND=wasm|webgpu`); override
`WAVECUT_PLAYWRIGHT_ROOT`, `WAVECUT_CHROME_CHANNEL`, or `WAVECUT_WLLAMA_MODULE`
when dependencies are outside the sibling Bonsai tree. Optional native/browser
tests skip by default; the qualified bundle test runs whenever prepared
artifacts are present.

Tests cover both quantizations, actual hybrid attention/recurrent restoration, native scheduler cache counts, exact deterministic completion equivalence, private suffix/owner changes, worker restart and disk reuse, checksum corruption, checksum-valid truncated native state, lazy rebuilding, no third retry, epoch replacement, cancellation/concurrency, structured schema/tool isolation, unrelated storage sentinels, and native dialog park/restore: exact continuation after an unrelated prompt used the slot, a checkpoint rewind of an edited tail versus a full re-prefill without it, and rejected restore inputs that leave an empty slot. Source patch replay is checked against a fresh pinned checkout. The 2026-09-26 heap check had two parts. A host replica of the patched glue, `wllama_malloc` and park/restore bodies measured a 2.00 x (S+C) peak in both directions, where it was 4.5 x S for park and 3.25 x S for restore before, and nothing left over after the next call. In the real wasm, a rejected 700 MiB restore raised the memory high-water mark to 1451 MiB instead of 2543 MiB. Go tests also cover host capability negotiation, legacy clean fallback and metadata-only recovery.

On 2026-09-22 the qualified Emscripten 6.0.10 artifact restored **89 of 127 input tokens**: native `prompt_n` dropped from **127 to 38** on Q1 and Q2, a **70.1% reduction in evaluated prompt tokens**. CPU native prefill was 66.0 -> 21.2 ms (Q1), 58.1 -> 17.5 ms (Q2); snapshot restore added 2.1–3.1 ms. WebGPU native prefill was 229.3 -> 92.3 ms (Q1), 223.4 -> 85.6 ms (Q2); restore added 3.8–4.4 ms. Full cold WebGPU time includes shader compilation and is not an appropriate steady-state speedup claim.

These are deterministic **tiny random Qwen3.5 hybrid fixtures**, not a 27B language-quality or production-latency benchmark. Real 27B acceleration depends on reusable instruction tokens, snapshot size, GPU readback/upload and disk speed. At an observed uncached 0.6–0.7 token/s, skipping N instruction tokens avoids roughly N/0.7 to N/0.6 seconds of compute, minus restore overhead; this is an estimate, not a measured 27B result. Runtime telemetry (status `miss`/`memory`/`disk`/`live`/`bypass`/`fallback`, prefix/prompt/restored/reused/evaluated token counts, snapshot bytes, timings, fixed fallback/live-reset categories and `persistenceUnavailable`) is returned with each generation; `bypass` marks a call the host sent past the static path after a Stop or for a crash retry, and a call without a plan (live, bypass, uncached retry, failed plan) reports the native reused + evaluated counts as its prompt size. It is validated by the host and stored in the agent call archive terminal record (`prefix_cache`). It contains no cache key, prompt, owner, memory content or raw native error.

Only the qualified JSPI runtime advertises `system-prefix/1`; compat/older engines use clean prefill. Media, speculative decoding and multi-slot contexts are outside the native prefix contract. Dynamic history is reused only by the same dialog's live continuation; a changed system status, edited/compacted history or another owner re-evaluates it after the static prefix. Cancel recovery deliberately retains the existing clean-prefill barrier.
