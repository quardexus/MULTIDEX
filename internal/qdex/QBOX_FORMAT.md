# QBOX 1 and QBOX 2

QBOX is a ZIP package with a root `manifest.json` and the existing detached
`signature.json`. The canonical suffix remains `.qbox`; legacy `.qdex` input
remains supported. Application versions, QBOX versions, module API versions,
stack provider versions and MCP protocol revisions are independent.

`format_version: "2.0"` selects the new package contract. Omission continues
to mean immutable legacy 1.0. `qdex.Version` and `ValidateVersion` deliberately
remain the v1 writer/installer gate; dual-version consumers opt into
`DecodePackageManifest`. Reading does not rewrite, re-sign or migrate bytes.

## Wire contract

The structural schema is [qbox-2.0.schema.json](qbox-2.0.schema.json). The Go
reader additionally enforces duplicate-key, byte-size, cross-reference, path,
target, source/evidence and artifact-content invariants that JSON Schema alone
does not express. Maximum manifest size is 1 MiB; maximum ZIP entries 100000;
JSON depth is at most 128. All required arrays are explicit, including empty
arrays. Null does not substitute for an empty array or required boolean.

Existing top-level identity, presentation, console, permissions, module API and
QBOX `dependencies` remain separate from the new strict `package` object.
Existing `compatibility` keeps the deployed Store envelope:

```json
{"targets":["windows-amd64","linux-amd64","darwin-arm64"],"min_host_version":"0.7.160"}
```

Explicit targets and required-features arrays cannot be empty. Omission of a
constraint differs from an invalid declaration. An unsupported required feature
is rejected at admission before filesystem activation. Optional `extensions`
inside `package` use namespaced keys and bounded JSON; unknown optional data
does not grant features, execute hooks or override any core field.

| `package` field | Meaning |
|---|---|
| `components` | Frontend/backend components with namespaced provider ID, pinned provider SemVer and build profile |
| `targets` | Exact target IDs; optional minimum OS, ABI and required features |
| `artifacts` | Unique ID/path, role, SHA-256, byte size, component and exact target set |
| `launches` | One structured launch per target for backend packages; none for frontend-only packages |
| `requirements` | Explicit build/runtime/native/external arrays; installed QBOX dependencies stay at the top level |
| `source` | Include/omit policy, editable artifact IDs, source snapshot SHA-256 and explicit omission provenance |
| `build` | Recipe SHA-256, provider/toolchain pins, lock artifact IDs |
| `evidence` | Compact attributable receipts bound to target/artifact/source/recipe digests |
| `extensions` | Optional namespaced data, not executable extension hooks |

The six modeled targets are Windows/Linux/Darwin × amd64/arm64. Presence in
this model does not mean a native runner exists or that the package ran there.
`package.targets` must exactly equal `compatibility.targets`. Multiple CPU
architectures of the same OS are represented independently. Per-target ABI and
minimum OS requirements must be proven by host capabilities, not guessed.

Artifact target array `[]` means shared bytes; executable/library artifacts
must instead name exact targets. Native headers are checked against every
advertised target. A universal Mach-O can prove both Mac CPU types. This is
machine-header evidence only, not an execution test. All regular payload files
except `manifest.json` and `signature.json` must be declared artifacts.

Paths are relative, portable, case-alias-free and have no traversal, drive,
UNC, symlink or device-name semantics. Digests and sizes are verified against
actual decompressed ZIP bytes. A manifest from another archive cannot stand in
for the exact bytes being verified. Existing signature verification remains
mandatory for trusted installation; artifact checks alone do not identify an
author or confer trust.

## Launch and environment

A launch uses either `executable: <artifact-id>` or
`runtime: <requirement-id>` plus `entrypoint: <artifact-id>`. `args` remains an
array, `cwd` is package-relative or `.`, and environment values are named
`env_refs`, never package-embedded secrets. The host resolves permitted
references; `PORT` can only refer to `host.port`. The runtime entrypoint is
prepended as one absolute argv element without word splitting.

For managed runtimes, optional `runtime_args` precede that entrypoint and `args`
follow it: JVM uses `["-jar"]`; PHP's built-in server uses
`["-S","127.0.0.1:${PORT}"]`. Native executable launches cannot declare
`runtime_args`. The exact argv contract permits host placeholders `${PORT}`,
`${APP_DIR}` (launch working directory) and `${APP_NAME}`; other text stays
literal. There is no shell evaluation or arbitrary environment interpolation.

Runtime requirements refer to exact host-resolved versions, optionally pinned
locks/distribution digests. Build SDKs are not runtime prerequisites. Optional
requirements remain optional; a launch runtime must be a required applicable
runtime. Neither a pathname nor an author claim proves a resolved runtime.

A requirement's optional `provider: {id, version}` pins the resolving adapter;
its own `version` pins the runtime, not the adapter. With no provider link,
the requirement ID must directly name a registered provider. Hosts must not
guess an adapter for an unknown local requirement ID.

HTTP readiness remains **GET `/health` at the module root**, with host-provided
`PORT`. GUI may be served at `/`; business APIs ordinarily use `/api/...`.
QBOX 2 does not change module API 1.0. Process-only readiness is explicit.
Readiness deadlines, graceful shutdown and process limits are structured fields.
The current Multidex/Dexus executor supports bounded HTTP GET `/health` and
explicit process readiness. It resolves only `host.port`, `host.app_dir` and
`host.app_name` environment references. It rejects nonzero graceful-shutdown
intervals or resource limits for native launches before stopping an existing module: its supported
shutdown is immediate process-tree termination (`grace_ms: 0`). Schema
acceptance is not evidence that a particular host enforced additional limits.

Multidex integration uses `InstallOptions` (context, host capabilities and exact
runtime executables), `StageInstallWithOptions` and
`StageInstallVerifiedWithOptions`. Legacy staging wrappers refuse QBOX 2 until
the caller supplies these options. `Result.StructuredLaunch` and
`InstalledLaunchWithOptions` carry the same executable/argv/cwd on initial
installation, restart and rollback. `InstalledCommand` refuses to flatten QBOX
2 into a shell string. Dexus persists explicit argv as a YAML command sequence.

## Source distribution and evidence

New builds **include editable project source by default**. The writer fills an
absent source policy with `include`; the reader requires explicit policy in
already built QBOX 2 bytes. `source.artifacts` names actual digest-bound files
or a source archive. Runtime-required JS/Python/frontend files can serve both
roles without duplicate payloads. A native executable is not editable source.

Omitting editable project/source-map files requires `policy: "omit"`, an empty
source-artifact list and `omission: {reason, choice_ref}` tied to an explicit
user choice in the host build specification. **A package-supplied choice_ref is
provenance, never authorization**; the host planner must check the actual user
decision. A model cannot elect omission merely to shrink a package. Runtime-
required files remain, and omission does not promise that interpreted code is
secret. Old packages without source metadata remain valid and are reported as
legacy/undeclared availability rather than fabricated source coverage.

Store projects optional `source: {policy, available, reason?}` on the exact
release, product and update. The native exporter derives it only after strict
package and artifact-byte verification; author-supplied top-level `source` is
ignored. PHP mirrors validate the generated summary and descriptor/archive
digest pair. Historical envelope-only/legacy entries omit this field. A
declared omission is not a claim that runtime-required interpreted files are
secret, and a declared inclusion is not author identity or permission evidence.

`SourceSnapshotSHA256` hashes compact JSON records
`[{"path":...,"size":...,"sha256":...},...]`, sorted by exact UTF-8 path.
For include policy these are the actual archive paths and byte records of
`source.artifacts`; `IncludedSourceSnapshotSHA256` derives that fingerprint and
the reader verifies the binding before checking the actual artifact bytes.
For omit policy the snapshot represents unavailable original editable files,
so its digest remains attributable provenance and cannot be byte-verified by
the recipient. It is SHA-256, not a Git SHA-1 commit. Source, recipe and artifact
digests in every receipt must agree with the package. Receipts remain author
claims until a host verifies the issuer and external evidence; an author cannot
turn `kind: "built"` into a trusted runtime or functional test.

## Migration and acceptance

The explicit v2 writer is `EncodeManifestV2`; ordinary v1 writers keep their
current default. A rebuild gets a new application version and new signature.
Published or installed bytes are never converted in place. Original source
metadata and API declarations survive the new manifest writer; parallel legacy
`command`/`executable` fields are removed instead of leaving two launch truths.
Legacy `runtime.go_build` belongs to v1 and must be replaced by the new build
provenance on v2 rebuilds.

For v1, static `index` with no command/executable is portable subject to its
declared OS restrictions. An OS-only executable map does not prove architecture.
`SelectPackageArchiveTarget` can establish native CPU from PE/ELF/Mach-O bytes;
unknown script/native dependencies are not silently declared cross-platform.
Legacy installation entrypoints preserve their existing v1 behavior.

Installation validates the signed snapshot, target and runtime preparation
before activation. A cancelled staged transaction cannot activate; after swap,
receipts describe the actual committed result. Existing rooted backup/rollback
preserves the previous installation on failure. Host rollback must independently
check whether its supported readers can retain installed QBOX 2 packages; this
format library does not silently delete or downgrade them.

Unit/in-process coverage: the package, native-target and source fingerprint
tests of this format library and of `internal/installer`, and Dexus
`internal/config/module_argv_test.go`. They cover actual
signed archive/stage/swap/rollback, malformed declarations, changed bytes,
unsupported environments and cancellation. Header fixtures and mock runtime
resolution do not replace native process/runner lifecycle tests on three OSes.

## Container targets (host 0.8.0 or later)

Native target IDs keep their existing meaning. Docker adds four distinct IDs:
`docker-linux-amd64`, `docker-linux-arm64`, `docker-windows-amd64` and
`docker-windows-arm64`. These are execution targets of the selected daemon,
not aliases for the shell OS. Selection requires explicit matching
`HostCapabilities.ContainerTarget` from fresh daemon evidence. A package with
any container launch requires `compatibility.min_host_version >= 0.8.0`.
Declaring a target is not proof of a native test on that platform.

A container target has exactly one launch containing
`container: {image_artifact, image_id, port, data_path?}`. `image_artifact`
references an indexed `container-image` artifact for that one exact target.
`image_id` is an immutable `sha256:` identity; the archive is included for
offline installation. Native executable/runtime fields, runtime arguments,
host environment references and non-dot CWD are forbidden for that launch.
`args` replaces the image command as an argv array, without a shell.
Readiness is HTTP `GET /health` on the module root. Container frontend-only
targets need this launch too; native static frontend targets have no launch.

`VerifyContainerArchive` streams one untagged Docker-save TAR. It validates
safe unique regular entries, config OS/CPU, config `rootfs.diff_ids`, and
actual layer hashes. Docker 29's OCI index/manifest image identities bind
through digest/size-checked descriptors to the selected config and layers;
gzip layer blobs are verified against their uncompressed diff IDs. Mutable
repository tags, conflicting target metadata and unbound image IDs fail.
No layer is extracted during validation. Unsupported encodings fail rather
than becoming verified target support.

Each declared image is bounded to 8 GiB; Multidex allows at most 32 GiB of
images plus its existing 512 MiB ordinary expanded payload. Ordinary files
retain the 128 MiB entry limit and ordinary packages the 100 MiB whole-file
limit. ZIP64 metadata is accepted only after entry-count/central-directory
bounds. A filename suffix cannot grant the image exception. Image bytes are
binary distribution data, not editable project source; source inclusion and
explicit omission rules above remain unchanged.

The Dexus runtime publishes only loopback ingress and uses journalled,
label-verified module-owned containers. Optional `data_path` uses a retained
named data volume, never a host mount. See
[Dexus `dockerclient/README.md`](https://github.com/quardexus/dexus/blob/main/dockerclient/README.md) for
ownership, cancellation, resource and module API capability boundaries.
