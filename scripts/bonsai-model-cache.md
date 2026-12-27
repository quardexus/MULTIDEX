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

Cache compatibility is covered by unit and browser checks covering old and
current workers, OPFS CacheManager inspection, metadata repair/write failure,
conservative probing, and poisoned shard rejection without network downloads.
