# Bonsai 2 native overlay

`bonsai2.patch` is applied after `base.patch` and `prefix.patch` to the pinned
Wllama/llama.cpp revisions recorded in `contract.json`. Build it only through
`../build-bonsai-prefix-native.ps1`. The contract pins every touched source file,
all three patches, the toolchain and the resulting JavaScript/WASM bytes.

The implementation is based on the official Prism llama.cpp release
[`prism-b10709-9a9394a`](https://github.com/PrismML-Eng/llama.cpp/tree/9a9394a895b96003ca842a6041cb28ac49a108f7).
The official format requirements are described in
[MODEL-FORMATS.md](https://github.com/PrismML-Eng/Bonsai-demo/blob/main/MODEL-FORMATS.md)
and the [model card](https://huggingface.co/prism-ml/Ternary-Bonsai-2-27B-gguf).

This overlay adds PQ2_0 as GGML type 142: 128 weights per 34-byte block. Existing
Q1_0/type41 (128/18) and Q2_0/type42 (64/18) retain their previous layouts and
kernels. PTQ1_0/type143 is deliberately not advertised in the catalog.

WebGPU limits outstanding submissions to two batches of 64 kernels and drains
them before admitting another batch. The previous unlimited queue could place
the entire graph behind a 30-second fence even on a progressing, busy GPU.
The 30-second watchdog and native queue/device errors remain unchanged. This
changes scheduling, not the model math or snapshot layout. The queue budget is
printed in the native backend report for verification.

PQ2 alone is insufficient. The model's explicit signed Hadamard metadata must
be applied to the forward projections, inverse embedding lookup, and grouped
GDN output input. The graph checks reject unsupported metadata or a folded
weight used without its transform. Activation memoization keys include the
whole transform, preventing different signs/permutations from sharing a result.
The portable implementation uses normalized dense 1024x1024 rotations on the
selected backend; a future FWHT optimization must preserve numerical parity.

WebGPU implements PQ2 get-rows, matrix-vector and batched matrix multiplication.
BF16 get-rows and multiplication decode integer storage into F32 explicitly;
the actual model's 96 alpha/beta tensors therefore remain on the same GPU graph.
The shader-f16 fallback also supports these integer-backed formats.

## Verification

Qualification harnesses and synthetic test fixtures are maintained outside this
core source distribution. When qualifying a native rebuild with an external
harness, the following environment flags control backend and cache modes:
`BONSAI2_NATIVE_TEST=1`,
`BONSAI2_NATIVE_BACKEND=wasm` or `webgpu`, and `BONSAI2_BLOCK=128` or `1024`.
`BONSAI2_LEGACY=q1|q2` selects the legacy pair;
`BONSAI2_FORCE_F32=1` masks shader-f16 in both the browser and native worker.
`BONSAI2_Q4_KV=1` requires WebGPU and requests Flash Attention with Q4 K/V
storage in both fixture models. The test checks the native logs for actual
Q4 storage and enabled Flash Attention, so a silent fallback to F32 KV fails.
Combine it with `BONSAI2_FORCE_F32=1` to qualify the no-shader-f16 path.
Reports include the loader/WASM sizes and hashes; this mode writes a separate
`result-webgpu-<block>-q4-kv.json` without replacing the ordinary F32-KV report.
Its served vendor wrapper uses the same native capability handshake as the
shipping compiled worker, and its resulting hash is included in the report.
`BONSAI2_CONTEXT=163840` additionally qualifies the requested full-size context
allocation on the tiny model; the default numerical fixture context is 512.
`BONSAI2_THREADS=2` also exercises imported shared memory. The qualification
bridge takes the JSPI maximum from the exact generated loader (8 GiB for the
new payload) and preserves the 4 GiB compat limit; native logs must confirm
that the requested pthread pool actually ran. The default remains one thread.
Explicit paths can be supplied with `BONSAI2_NATIVE_ROOT`, `BONSAI2_FIXTURES`,
`WAVECUT_WLLAMA_MODULE` and `WAVECUT_PLAYWRIGHT_ROOT`.

Each run compares at least 1285 token log probabilities, greedy output, full GPU layer
placement and the single-graph invariant. Empty special-token labels are
excluded because the completion API renders three different IDs identically.
This numerical test complements, and does not replace, a full official 27B
model load/generate/unload/cache-only-reload smoke and reference-token check.
The 2026-09-26 dialog park rebuild changed only `prefix.patch`; it re-ran the
wasm PQ2 block 128 and 1024 fixtures with identical comparison counts and
maximum errors. The recorded 27B smoke predates it
(`previousNativeAssets` in `bonsai2-qualification.json`).

The 2026-09-27 queue revision has a separate measurement record in
`queue-qualification-0.7.23.json`. Its full 27B smoke used context 163840,
batches 8/8, Q4 KV and WebGPU FP16 with all 65 layers on GPU. The 35-token
prompt produced the same Paris token before and after a cache-only weight
reload. PQ2 block1024 FP16/FP32 numerical tests and the native Q1/Q2 snapshot
regression also passed. This short smoke does not reproduce the original
multi-hour 14284-token call or establish long-prompt throughput.

The final `bonsai2-runtime-patch.js` runs after the existing four packaging
patches. It validates the preceding main/worker SHA receipts and the new native
capability before extending both compiled manifest parsers and the model list.
Legacy model entries, hashes, URLs and persistent cache keys are preserved.
`../bonsai2-source.patch` records the corresponding TypeScript/UI/manifest edits
for the canonical source working copy. Release staging uses the reviewed frozen
dist and deterministic overlays; it does not depend on an uncommitted root tree.
