# Application building and upgrades

Ordinary releases from 0.7.7 use the `tools/8` host when the app bus is enabled.
The former `agent_development` build tag is a no-op. Without the bus, plain chat
remains available. In 0.8.0 the current planned workflow builds QBOX2 packages
through the shared environment/project manager. Its nine stack families are
static Web, JS/TS Node, Go, Python, PHP, .NET, Java/JVM, Rust and C/C++. The
selected provider/profile determines supported entrypoints, dependencies and
exact targets; a family name does not promise every framework or OS/CPU.
Native Windows/macOS/Linux and Docker Linux/Windows are separate delivery
categories, each with an explicit CPU architecture.

Start with `stacks.list` and `projects.plan`. Resolve `input_required` through
the offered user choices and `projects.configure` at its exact revision.
Prepare/attach missing SDKs through the environment operations and inspect
their original operation IDs. Once the plan is ready, pass its `plan_ref` and
`plan_revision` to `apps.stage` and `apps.build`. Do not also pass a legacy
`runtime` recipe. GUI, the native agent and both MCP protocol generations use
this same plan, adapter and build path.

The host pins actual SDK executables/versions and distinguishes build SDKs
from destination runtimes. Planned Node supports locked `npm ci` without
lifecycle scripts and TypeScript bundling; Python uses exact hashed wheels;
.NET uses locked self-contained publish, Java uses its plain-Java profile,
Rust uses `Cargo --locked`, and C/C++ uses a complete SDK with CMake install.
PHP supports dependency-free routers and locked Composer packages, and JVM
supports plain Java as well as locked Maven and Gradle profiles. Read the
selected `stacks/<id>` topic for its actual boundaries.

Editable project sources are included by default. Omission needs the user's
explicit per-project choice recorded through `projects.configure`; the model
cannot omit them to reduce package size. Runtime-required files remain.
Docker is discovered only: Multidex never installs, updates, starts or switches
the user's daemon. Container packages include verified offline image archives.
Backend HTTP host-bus uses/events currently fail with an explicit unsupported
capability before build/install; frame SDK and inbound HTTP APIs retain their
normal permissions. The authoritative instructions are the current
[build](../internal/agent/instructions/build-v8.md) and
[environments](../internal/agent/instructions/environments-v8.md) topics,
shared byte-for-byte with MCP. See also
[environment operations](DEVELOPMENT_ENVIRONMENTS.md).

An app request in the panel means a module installed inside Multidex. A loose
file in the inference provider's scratch directory is not an installed app.
The [architecture guide](agent-architecture.md) traces the complete request path.

For newly authored apps and requested navigation changes, agents prefer the
Multidex main-menu API for suitable top-level sections. The build/create/edit
instructions link directly to the separate lazy `app-integration` topic, which
owns the message protocol, selection, icons, localization and verification
example. Page-specific controls remain inside the app; a single-view app needs
no menu, explicit user preferences take precedence, and unrelated edits preserve
existing navigation. A short live host pointer also reaches saved `tools/8`
conversations without copying the menu protocol into their pinned root.

A request to create an app loads the current build instructions, accumulates an
immutable draft with `apps.stage`, finalizes it with `apps.build`, then separately
installs its signed package. Staging, build, installation and observed behavior
have separate receipts. File-change errors return to the model for correction
without partially saving a change set. Edit-from-version captures immutable archived sources
and checks the active revision again before installation.

The primary `tools/8` authoring path is `apps.stage` accumulation. It accepts the
same alias, metadata, version, `base_ref`/`fork_ref`, plan binding, API and changes as
the current builder, but saves a conversation-owned immutable `draft_ref` with
`staged:true,built:false` without compiling, signing or installing. Each next
stage uses the latest draft as `base_ref`; a failed stage does not advance it.
New draft files can be incomplete and required entry/icon validation waits until
final build. Complete the implementation, then call
`apps.build {app,base_ref:draft_ref,plan_ref,plan_revision,changes:[]}` and separately install its exact
`build_ref`. Compiler/package repairs may stage against a saved `candidate_ref`.
The old direct `apps.build` remains compatible; historical `tools/3` through
`tools/7` catalogues and documents do not gain `apps.stage` or the new change field.

Existing edits inspect `sources.open`, `sources.search` and `sources.read`, then
stage only the changed regions. One `op:"replace"` per path may group
`edits:[{search,replacement}]`, with the original file's `expected_sha256`.
Each search must occur exactly once in the original file; all ranges must be
disjoint, including self-overlap. Replacements apply simultaneously rather than
cascading. The legacy top-level `search`/`replacement` pair still works, but
cannot be combined with `edits`. This extends the current protocol; it does not
introduce an operations array or diff format. The existing 64-path/256-KiB call
bounds remain; larger work accumulates through successive drafts.

Stage receipts include bounded changed-file metadata and deleted paths, with
their totals and `files_truncated`. `sources.list/read/search` accept `draft_ref`
for the complete index and exact source windows. Use new hashes for each draft.
File-change failures return `error.code:"invalid_changes"`, `result.applied:false`
and `result.change_error` with a code and applicable `path`, zero-based
`edit_index`, `match_count`, `expected_sha256` and `actual_sha256`, plus a hint.
Codes distinguish `file_hash_mismatch`, `replace_not_found`, `replace_ambiguous`,
`replace_overlap` and malformed `invalid_changes`. No partial change set is saved.
The model rereads the intended base and corrects the operation rather than dropping
guards or repeating it.

Results review is OFF by default for both creation and edits: the agent reports
successful build/install receipts without opening or exercising the result solely
for review. When the setting is ON, or verification is explicitly requested, it
checks the requested and directly affected behavior and repairs scoped issues.
Source/contract inspection, compilation, package validation and required tests
remain in place. Live host guidance refreshes current authoring instructions in
existing conversations without rewriting their pinned system prompts.

Installed module files share a bounded server queue. Up to four verified reads
per application and sixteen globally run concurrently; browser bursts can wait
up to fifteen seconds, with at most 32 queued requests per app and 128 globally.
Eligible requests are admitted in arrival order without letting a saturated app
block another app. Client cancellation removes its waiter and releases any slot
granted concurrently. Queue exhaustion or timeout returns HTTP 503 with
`Retry-After: 1`; an ordinary fifth JS/CSS request no longer fails immediately.
Parallel module imports do not need to be serialized to work around that limit.
Frame identity is retained across the wait and checked again before serving;
signature verification, revision binding and file-size limits remain enforced.

Edits from a historical version preserve that selected source. Their API must
remain compatible with the installed contract, including inherited declarations;
the build reports incompatibility before producing a package. The next version
advances beyond both archived versions and the active installation unless an
exact unused version is requested. The version
list can delete inactive archives without changing the running application.
Deletion and activation share the existing per-application lifecycle lock.

In `tools/8`, the model can inspect earlier implementations when the task needs
them. `sources.versions` lists local package history with active/latest markers,
channel, parent version and publication time when available. Each `(version, channel)`
pair is selectable; the same version can contain different bytes in different
channels. Its default page
is 20 entries, at most 50; a bounded response can be shorter, so continue from
the returned `next_offset`. `sources.open` accepts an optional exact `version`
and `channel: "stable" | "beta" | "nightly"`. A channel requires a version;
omitting the channel keeps stable/beta/nightly precedence for that version.
Omitting both captures the active installation. Historical source stays immutable
and does not activate, downgrade or restart anything. Its edit binding still
checks the current active revision. Earlier tool modes keep their active static
web source contract.

## Legacy QBOX1 runtime recipes

The no-plan `tools/8` authoring path remains compatible with existing QBOX1
projects. It does not describe planned QBOX2 capabilities above. In that path,
`apps.stage` accepts the same metadata and managed runtime recipe as `apps.build`:

```json
{"kind":"go","entrypoint":".","targets":["windows-amd64","linux-amd64","darwin-arm64"]}
```

Pass this object as `runtime`, alongside the usual app alias, `changes`, and
`base_ref` when editing an existing package. All three fields are required.
`entrypoint` is `.` or a clean package-relative main-package directory such as
`cmd/server`. Targets are Windows/Linux/macOS (`windows`, `linux`, `darwin`) and
`amd64` or `arm64`, with one to three targets and at most one architecture per OS.
Include the installation host's target when installing locally. Unknown runtimes,
null, path traversal, package patterns, shell arguments and duplicate OS targets
are rejected. Older tool modes do not expose this field.

For legacy web-to-Go migration, retain the existing alias and immutable source reference,
add `go.mod` and the main package, and preserve the frontend assets. The host writes
the binary launch metadata and a signed `runtime.go_build` recipe, compiles all
targets with `CGO_ENABLED=0`, then signs the package. It does not edit the installed
app until `apps.install` succeeds. Omitting `runtime` inherits the recipe through
failed-candidate repair, installation, source reopening and later edits. A complete
recipe can change the targets or entrypoint; arbitrary launch commands and reverse
migration to static web are not exposed. Classification and API declaration remain
separate fields and installed data stays under the existing app identity.

The process must serve the existing frontend and backend over HTTP on loopback at
the host-assigned `PORT`; keeping an HTML file does not make a native server serve
it. The lazy build instructions include a compilable `net/http` example that embeds
only explicitly selected frontend files. The process starts in the installed
package directory. Persistent state belongs in `MULTIDEX_APP_DATA_DIR`, disposable
state in `MULTIDEX_APP_RUNTIME_DIR`, outside the signed payload. HTTP bus handlers
validate the nonempty `MULTIDEX_BUS_TOKEN` against `X-Multidex-Bus-Token`; tokens
remain server-side. Runtime changes preserve API declarations unless `api` is
supplied, so the implementation must retain existing handlers or replace the full
declaration compatibly. Build/install receipts do not prove runtime behavior; UI/API checks follow the
current Results review setting or an explicit user request.

Legacy executable package edits require their captured Go module and main package.
The host recompiles the declared executable targets using the signed Go recipe,
or preserving the architecture and entrypoint recorded in older Go binaries,
with the root main package as a legacy fallback. It uses the installed Go toolchain, recompiling even for an asset
edit because a program can embed its frontend. Sources remain in the new signed
package for subsequent edits. Missing sources/toolchain and compilation errors
produce diagnostics and a repairable candidate; an old binary never counts as a
successful rebuild. Existing node/php/script packages retain their command and
runtime. Native command-only packages need a declared executable map; their
unsupported recipe produces a diagnostic. No package build scripts, `go generate`,
npm hooks or shell recipes run.
Compilation occurs only at final `apps.build` in the private candidate, followed
by the existing signing,
conditional installation and running-state restoration. A package that omitted
its build sources cannot be reconstructed from its executable alone.

## Shared package metadata and receipts

Current `tools/8` stages and builds accept an optional exact package `version`, such as
`"1.0.0"`, `"2.0.0-beta.1"` or `"2.0.0+build.7"`, for creation, source edits
and candidate repairs. It must follow the platform's package-version format
and fit 128 characters. It may be below the latest release, but cannot reuse an
installed or archived version (including case-only aliases). Version-only edits
use `base_ref`, `version` and `changes: []`, followed by `apps.install`.
The requested version survives signing, installation, source history and export.
An omitted version retains automatic numeric patch selection for new/source
builds and the candidate's version for repairs. Automatic version increments
alone still produce no package when authored content is unchanged. A suffixed
history requires an explicit version. Installation rechecks collisions under
the module lock before mutation. This field is separate from the fixed
`api[0].version: "1.0"` contract standard; older tool modes remain unchanged.

Current `tools/8` stages and builds can supply `type: "app" | "tool" | "skill"` to classify
new packages or change an existing package's classification. Omission preserves
the source/candidate type; new packages default to `app`. A classification-only
edit uses `sources.open`, `apps.stage` with `base_ref`, `type` and `changes: []`,
then `apps.build` from the draft and `apps.install`. For example, an installed app at `0.1.12` becomes a skill
at `0.1.13` if no later version exists. Old archives remain unchanged. Build and
install receipts include the resulting `type`. A stage may report `unchanged:true`
and still return a draft that must be finalized and validated by `apps.build`;
the legacy direct build path can produce no package when the type alone is unchanged.
Null, empty and unknown classifications are rejected.

Classification preserves package files, runtime, API and existing data. The HTTP
module catalogue exposes the installed `type` and its default `group_id`:
`apps`, `tools` or `skills`. Explicit user group assignments stay intact.
Package type `skill` is independent of composed `api.skills`; it does not add
capabilities or remove the package's frontend. The protected manifest is still
written by the host. Historical `tools/3` through `tools/7` cannot set this field.

Current `tools/8` stages and builds can supply an `api` list (currently one complete contract with `version: "1.0"`) for physical capabilities,
outgoing `uses`, events and composed `skills`. The host validates this with the
same MDX contract as installed packages. Browser handlers use frame transport
and `mdx.registerTool`; Go/native servers can expose HTTP handlers, including a
backend added through the managed runtime recipe. The
injected browser SDK supplies `mdx.call` for declared dependencies; native code
uses the same application bus. Omitting `api` preserves an existing
declaration. An explicit list replaces it in full; `null` is rejected.
Published names must remain compatible with the installed API, including when
repairing an unpublished candidate. Earlier `tools/3` through `tools/7` retain
their existing build contracts.

The host still creates the manifest and signs the package. API authoring does
not grant permissions: app-to-app methods retain existing consent/grant rules,
including destructive methods. The target module enforces resource access by
the trusted caller identity. Local app calls and host-identified main-agent
calls do not require an extra plan merely because their effects are destructive;
explicitly confirmed contracts retain their trusted UI plan.
The installation receipt includes the dependency permission diff. See
[Application API](APP_API.md) for the declaration and SDK details. Check the
installed capability through `apps.describe` and `apps.call`; declaring a
handler alone does not prove that it works.

`apps.list` and `apps.describe` include installed apps without an API in modes
`tools/2` through `tools/8`. `api_status` is `declared`, `none` or `invalid`;
apps without an API have an empty capability index. `tools/1` remains unchanged.
MCP and app-bus discovery continue to describe declared API capabilities.

The current agent can call local HTTP tools, frame tools and composed skills,
including writes. The bus retains schema validation and declared approval rules;
ordinary authorized writes need no additional conversation approval. DOM actions
work across live apps using an observed window identity and generation. The build workspace is under the installation's
security directory. A workspace failure disables source/build/install operations
while chat, inventory and DOM remain available.

Correctable tool failures return to the model. Uncertain writes can be reconciled
through reads without repeating the same action. Tool execution has no per-turn
action-count limit, including conversations with older pinned profiles. Legacy
`tool_action_limit` values are ignored; configuration updates write zero.
Cancellation and actual provider or tool failures remain effective.

Managed Claude calls receive the exact Multidex root through Claude's native
system-instruction file, with native tools and local customizations disabled.
The prompt is no longer disguised as a user-message preamble. The dispatch
archive records its actual bytes before process start and the temporary file
is removed after the process finishes.

On first use after upgrade, the built-in profile `core@1` that nobody has edited
moves once to `core@2` with the tools of the running release. Edited profiles
remain as saved. While the host has no tools (`bus.enabled` is false), new
conversations are plain ones and the saved profile stays. Existing conversations keep their embedded profile, mode and exact
prompt; older tool modes need a new conversation or explicit profile update to
gain the `tools/8` surface. Existing `tools/8` conversations receive a short live
host notice about immutable drafts, precise simultaneous replacements and current
planned stack builds, and reread the current build instructions,
so web-to-backend migration works without replacing that conversation or its pins. The flow-config
API can update an edited profile explicitly to `tools/8`. Stale profile references
and editor revisions receive a conflict. Earlier binaries cannot create sessions
from the new profile; releases are immutable and recovery is by a newer release.

The built-in model list offers Bonsai 27B Q1 and Bonsai 2.5 27B in its two
ternary packings, PQ2 (`builtin:v25_pq2`, 7.3 GB) and PTQ1 (`builtin:v25_ptq1`,
6.0 GB). Bonsai 2 27B PQ2 is no longer offered: a saved selection or route
naming `builtin:v2_pq2` runs on Bonsai 2.5 PQ2, and its weights are deleted
from the engine cache once Bonsai 2.5 PQ2 is downloaded and verified. The
first-generation ternary Bonsai 27B Q2 is not offered either, even when the
engine manifest still lists it: a saved selection or route naming `builtin:q2`
stays explicit and shows as unavailable instead of switching to another model,
and sending on it is refused with a visible message. Weights already downloaded
for it stay in the engine cache; the diagnostic
`POST /api/v1/debug/agent/builtin/cache/evict` with `{"variant":"q2"}` can still
reclaim them.
Bonsai 2.5 samples as its model card asks: 1.0/0.95/20 for native thinking and
min-p 0, which the host sends explicitly because the model files default it to
0.05.
The qualified native runtime implements PQ2 and PTQ1, signed Hadamard
transforms and BF16 WebGPU operations. Q1 model identities, URLs, hashes and
downloaded caches are preserved. The native contract pins the precise source
patches and WASM/JS bytes; packaging refuses an unqualified engine. See
[Bonsai 2 and 2.5 qualification](../scripts/bonsai-prefix-native/BONSAI2.md).
