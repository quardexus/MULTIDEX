# Model cache compatibility

Worker and parent asset hashes, the native runtime identity, and derived KV cache
identities do not change the Wllama model storage namespace. Unload releases the
native model; it does not remove OPFS shards. Model cache remains tied to the
engine's browser origin and persistent profile.

`bonsai-model-cache.js` also preserves older repository-revision URLs. Wllama's
physical key includes SHA-1 of the complete URL, so a changed Hugging Face commit
would otherwise hide unchanged downloaded weights. When the requested key is
missing or truncated, inspection searches existing entries for the exact manifest
SHA-256, metadata size and physical size. It opens the old key directly, without
copying, renaming, downloading or deleting any shard. Another variant can only
match if the complete content identity is identical.

A metadata-only status probe requires the complete existing attestation. An actual
cache-only load still hashes all shard bytes against the current manifest before
accepting them, including files found under older URLs. Missing or damaged
metadata at the requested key can be repaired only after this full verification.
Metadata repair is best effort: inability to write it does not invalidate verified
bytes. A later metadata-only probe remains conservative until repair succeeds.

Inspection never deletes model bytes, even when the size or checksum is wrong.
Explicit download/eviction operations retain their existing behavior. KV snapshot
recovery remains confined to its separate derived-state database. This code cannot
recover files already removed by browser storage cleanup, nor move them between
browser profiles or origins.

## Verification

Cache compatibility is covered by unit and persistent-browser regression suites
that exercise old and current production workers, their actual OPFS CacheManager,
hashing, inspection and unload. They cover Q1/Q2, a full
persistent-browser restart, changed worker asset names, changed repository URLs,
metadata repair/write failure, conservative probing and poisoned shard rejection.
They forbid network downloads and check that physical storage and the other
variant remain unchanged.

An optional larger regression verifies a pre-existing real Q1 cache against the
current pinned manifest when supplied an **EBWebView profile root** and its old
origin via `WAVECUT_LEGACY_MODEL_PROFILE` and `WAVECUT_LEGACY_MODEL_ORIGIN`.

The original profile is read only. The test copies only `Default/File System` and
`Default/WebStorage` into its own temporary profile, serves every request locally,
hashes the old shards with both workers around a browser restart, and removes only
its own temporary copy. It requires about 3.8 GB of temporary disk space and never
loads a 27B native context. This verifies cache availability/integrity, not model
inference quality or a WebView2 shutdown implementation.

On 2026-09-22 this regression passed against eight real legacy Q1 shards totaling
3,803,453,440 bytes: repository revision `d85382fa09fe868c0242d81488dfc2edd8d3729b`
to `112ea7a1a6229bde132b176b9a72477a7ecfde64`, with unchanged physical names,
sizes and metadata and zero network requests. Total test time was 214 seconds,
including copying; the old/unload/new verification sequence took 186 seconds.
