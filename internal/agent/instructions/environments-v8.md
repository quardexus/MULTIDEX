# Development environments and project choices

Container build interruption is not permission to resubmit. A failure containing
`operation_id` refers to a durable host journal. Read `apps.build_status` with
that exact ID: `outcome_unknown` stays uncertain, `image_verified` proves only an
owned image exists (not a ready signed package), and `image_removed` proves its
cleanup completed. This read checks the original engine and exact operation
label without rebuilding, pulling or removing images. If the engine cannot be
verified, retain the unresolved outcome and report it.

Multidex supplies one environment manager to its local agent, GUI and external
MCP clients. Read `stacks.list` for real providers, profiles, installed/pinned
environments, exact OS/architecture capabilities and unavailable reasons.
Supported, available, built, installed and verified are separate facts.
Do not infer cross-platform support from a language name or a successful build
for one target. An unavailable target must not be advertised as tested.

Before creating a module, call `projects.plan` with its project alias and whether
it needs a backend. Add a provider/profile and target set only when
the request or existing project establishes them. A suggestion ranks actual
usage; it is not a user decision. If the result is `input_required`, present its
choices and use `projects.configure` with the returned `plan_ref`,
`expected_revision` and exact option IDs. Do not invent options. A changed
revision requires reading `projects.status` and reconsidering the new choices.
When a choice has `multiple:true`, the native configure answer is a string of
distinct comma-separated option IDs, for example
`answers:{targets:"windows-amd64,docker-linux-amd64"}`. Modern MCP's form uses
an actual multi-select array and the host converts it to this same native
contract. A suggestion or a form default alone is never a submitted answer.
The GUI can answer the same durable plan. Modern MCP can present a form; legacy
clients use these same plan/configure actions. Empty environment choices mean
prepare or attach a compatible environment first, then read `projects.status`.
An accepted configuration is not a build or an installation.

`spec.interfaces` says how a person uses the module: `gui` (its page, the
default), `cli` (its own terminal interface) or both. It is an option, not a
question: set `interfaces` in `projects.plan` when the request asks for a
terminal interface, or change it later with `projects.configure` and
`answers:{interfaces:"gui,cli"}`. A change of an existing package starts with
what that package has. `cli` needs a backend stack other than PHP and at least
one target that is not a container. Read build/console before writing one.

Sources are included by default. Never omit them based on a provider, target,
model preference, package declaration or global default. Only after the user
explicitly chooses omission, call `projects.configure` with
`source_choice:{policy:"omit",reason:"the user's concrete reason"}`. The host
persists a decision reference for the build. Runtime JavaScript/Python files
needed to run the package remain even when development sources are omitted.
Use policy `include` to restore inclusion. A source decision is not an API
confirmation: capabilities requiring `confirm:true` still need trusted approval.

`stacks.probe` discovers a registered provider's executables. `stacks.attach`
validates an exact existing path without changing PATH. `stacks.prepare`
prepares a verified isolated runtime/toolchain when that provider supports it.
These return asynchronous operations: use `stacks.status` until terminal.
`stacks.cancel` is cooperative; preserve unknown outcomes and inspect existing
receipts instead of starting a replacement operation blindly. MCP's outer
`development__status` records acceptance of the stack operation; its nested
operation ID belongs to `stacks.status`. Disconnecting does not cancel work.
`stacks.remove` refuses environments with active leases. `stacks.preferences`
changes host-wide defaults using the current catalogue revision; project
configuration does not change these defaults.

For the built-in agent, `input_required` means explain the concrete choice and
wait for the user or the plan card; do not repeatedly poll status or choose a
suggestion on their behalf. The GUI's Save and continue action supplies the
same conversation with the saved plan reference and revision. Refresh once,
then continue with that ready plan. Pass `plan_ref` and `plan_revision` together
to `apps.stage` and `apps.build`; the host resolves its provider, environment,
targets and source decision. The old recipe-only route remains compatible for
existing QBOX 1 projects (build/legacy).

Custom provider integration is executable code, not a sandbox. Register a
namespaced `mdx-stack-provider/1` descriptor with `stacks.register` only as part
of the user's requested integration. It includes `id`, `version`, `contract`,
`name`, `builtin:false`, `executable_names`, `version_args`, `version_pattern`,
`profiles` and `allowed_actions`. Each profile declares `id`, `name`, `backend`,
`runtime_required`, `entrypoint`, `output` (web/interpreted/binary), `template`,
`instructions` and `capabilities`. Each capability names an exact `target`,
`build` (native/cross/remote/unavailable), `run`, and unavailable reason/message.
The required `adapter` declares its executable path, SHA-256 and argument array.
Use arguments, not shell strings. A custom ID cannot shadow a built-in provider;
declarations never count as execution or test evidence. The host validates
identities, descriptors, executable hashes and currently supported actions.

For a distributable provider use the ordinary planned builder to produce a
signed QBOX2 tool. Select a native binary build profile and exact adapter targets;
stage a manifest with type:"tool", frontend:true, index:"index.html" and an
informational page. The adapter implements stdin/stdout mdx-stack-adapter/1,
not an HTTP server. Include stack-provider.json with this shape:
`{"schema":"mdx-stack-package/1","provider":{...},"adapters":{"windows-amd64":".multidex-build/windows-amd64/app.exe"},"arguments":[]}`.
The provider object uses the descriptor fields above but omits adapter (the
host fills its immutable path/hash). Its version equals the manifest version.
Each adapters value names the compiler's actual generated executable path;
for Go this is .multidex-build/<target>/app, or app.exe on Windows. Include
every chosen native target. Do not stage generated files or invent artifact IDs:
the builder validates outputs, replaces paths with indexed artifact IDs and
signs the multidex.stack-provider extension. The informational frontend has
no HTTP launch and the provider never becomes an autostart application.

Each profile's template and instructions point to actual nonempty UTF-8 files
inside the source tree, at most 256 KiB each. These runtime resources remain
even when the user explicitly omits editable project sources. The installed
adapter is executable code with host privileges. During import it must answer
self_check with protocol:"mdx-stack-adapter/1", the same provider_id,
provider_version and target, passed:true, and checks containing prepare, build,
cancel, templates and instructions. Do not modify the signed bundle. This
bounded check certifies only the current host; declarations are not evidence
of another target having been tested.

Install a built workspace artifact through apps.install; import an existing
signed package with stacks.import(package_path,expected_version?). Read its
stack operation to completion. Updates require the current expected version;
apps.install names that field expected_provider_version. They must use the
same publisher and a newer version. Old project/environment pins keep their
immutable older adapter. Lower-level stacks.update(provider,expected_version)
updates a raw development registration; bundled providers require a signed
package update. Never overwrite an existing version or replay an unknown result.
Success has provider_installed:true and module_installed:false: do not call
app.open for this result. Read stacks.resource(provider_id,provider_version,
profile_id,kind) with kind template or instructions to retrieve the selected
version's verified bytes. A raw descriptor alone has no signed resource bundle.

For Node, submit package.json and package-lock.json v2/v3 for dependencies;
the host runs pinned npm ci without lifecycle scripts or bin links. Workspaces,
file/Git dependencies and dependencies needing install scripts require another
verified profile. Plain JS keeps its file structure; TS/TSX/JSX is bundled with
external npm packages. Use self-contained JSON tsconfig, no external extends.
For Python, export runtime dependencies to requirements.lock with exact ==
versions and SHA-256 hashes. The host accepts wheels only, checks Python syntax
and supplies an isolated bootstrap with the private vendor directory. PHP's
default HTTP profile handles dependency-free routers; composer-http requires
the pinned Composer companion plus composer.lock and SHA256 dist archive lock.
Use stacks.prepare with profile_id for the selected extra tooling. Read
stacks/php for platform preparation limits. All three profiles retain a runtime
working directory for relative assets.

To add Composer to an already attached PHP, pass both environment_id and
profile_id multidex.php/composer-http to stacks.prepare. The operation keeps
the existing PHP unchanged, installs only pinned tools in owned storage and
returns a composite environment. Select its new environment_id; never claim
that a bare system runtime already includes the requested tools. Base/runtime
leases and the separate tool receipt survive restart and prevent unsafe removal.

JVM adds maven-http and gradle-http profiles, including explicitly locked Kotlin
plugins; prepare the full matching Maven/Gradle tooling with the JDK. Read
stacks/jvm for offline Maven repository locks and strict Gradle verification.
.NET offers self-contained http and framework-dependent-http; the latter pins
actual shared-framework versions independently of SDK versions. Runtime-only
dotnet environments support launch but cannot be selected for compilation.
Read stacks/dotnet before choosing deployment depth.

Custom adapters receive mdx-stack-adapter/1 action build with the pinned spec,
environment, captured source_dir/source_files, owned work_dir and output_dir.
They return one strict JSON receipt with protocol, launches, runtime_files and
native_files. Paths and optional cwd are relative to output_dir. Every actual
output must be listed. Each backend target needs an executable launch or a
runtime equal to the selected provider ID with an entrypoint. The host supplies
PORT/readiness and validates outputs, hashes, target headers and source integrity.
Bootstrap preparation remains a separate journalled environment operation.

Container delivery (QBOX2, host 0.8.0 and later) is separate from the language
stack. Read stacks.list for the discovered Docker engine and exact available
docker-linux-amd64/arm64 or docker-windows-amd64 targets. Native and container
targets may share a project plan. A container-only plan needs no host language
SDK. Multidex discovers existing local Docker only: it never installs, updates,
starts or switches Docker, assumes no emulation, and accepts no remote daemon.
Use the selected host-owned template; do not invent a Dockerfile or manual pull
at installation. The builder resolves official base digests and embeds the exact
image archive, image ID and SHA-256 in QBOX. Source inclusion remains default;
source omission removes authoring inputs, never executable JS/Python/PHP code.
Never place credentials, .env files or private keys in project build sources.
Container HTTP servers bind 0.0.0.0 and the assigned PORT (internal port3000),
with /health, GUI / and declared API routes. Persist data under the provided
container data directory, never a host path or Docker socket. apps.install may
take target to select one actual packaged native/container payload; it cannot
create an unsupported image or change Docker's mode. Windows images must match
the discovered kernel family; unavailable recipes return a typed reason.

Current container profiles: Linux supports the nine built-in stacks; Node uses
locked npm without scripts, Python requires hashed wheels, PHP is dependency
free, .NET targets net10.0, Java is plain JDK25 (no Maven/Gradle/Kotlin), Rust
requires Cargo.lock, CMake installs exactly one executable in its output root.
Windows amd64 recipes cover Web, Go, Python, .NET10 and plain Java on verified
Server2022/2025 kernels. Other Windows recipes require a verified SDK image
adapter; do not describe unit-tested Windows templates as live Windows proof.

Module backends retain the shared HTTP contract: assigned PORT, readiness at
`/health`, GUI at the root, application capabilities under declared `/api`
routes, module-relative URLs, and conditional authenticated `/_dexus/init`.
Expose useful module APIs to other modules and the main agent, and use the
Multidex menu/UI integration where appropriate. Read build/server, app-api and
app-integration for their exact contracts before authoring files.

For Composer, Maven and Gradle, stage declarations and call apps.dependencies
with the exact draft base_ref and ready plan_ref/plan_revision. This uses the
pinned environment to generate real locks in a NEW draft without a distributable
build or installation. Never invent archive hashes. Read build for preservation,
explicit refresh and interruption recovery. Developer scratch is not a sandbox.
