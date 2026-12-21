# Development environment operations

The shared environment manager backs Settings, the built-in agent and MCP.
API hosts open it with managed preparation enabled; tests and embedding hosts
can supply their own `Acquirer` or leave automatic preparation disabled.
Managed preparation never edits the global PATH or replaces a system SDK.

`probe` discovers existing tools, `attach` verifies a chosen executable,
`prepare` acquires a managed environment, and `remove` detaches or removes an
environment subject to leases. Every mutation has an owner-scoped stable
`request_id` and a durable operation ID. Repeating the same request returns
its existing receipt. Different arguments under the same ID are a conflict.
Closing a browser or disconnecting MCP does not cancel accepted work; use the
explicit cancel operation and inspect the original operation afterward.

Built-in acquisition supports verified archive recipes for Go, Node, Python,
.NET, JVM and Rust on the supported host targets. Availability is evaluated
per provider and target: PHP automatic preparation currently requires the
official Windows amd64 archive and its native runtime dependencies; C/C++
requires an attached compiler/CMake/OS SDK toolchain. An advertised acquisition
recipe is not a record of native execution on every OS. Static Web requires
no external SDK. The catalog's `allowed_actions` contains actionable reasons
when preparation is unavailable.

Windows discovery resolves SDK manager junctions by file handle and bounded
Scoop `.shim` metadata to the actual executable, rejecting ambiguous arguments
or cycles. Visual Studio's bundled CMake/Ninja directories supplement desktop
PATH discovery. Rust MSVC and MSVC C/C++ require a pinned linker/toolset plus
Windows SDK; MinGW uses its own GNU linker and prerequisite libraries. The
environment records exact tool hashes, selected library/header evidence and
explicit include/library directories. These selected-file checks are not a
claim that every SDK byte has been hashed. A changed native SDK gets a distinct
environment identity; older records lacking this proof require a new probe
instead of preventing the manager from opening its saved state.

Custom providers declare a namespaced identity, version, guarded adapter and
bootstrap provider IDs. Descriptor validation rejects missing providers and
cycles before registration. Preparation resolves or prepares dependencies
through the same manager, before acquiring a bounded worker slot. This avoids
deadlock when a dependency chain is deeper than the worker pool.

Each newly prepared dependency receives a stable child request ID derived
from its parent operation and provider ID, preserving the parent's owner,
origin and project. `children` in the parent receipt references independent
operation receipts. `bootstrap` records the exact environments selected for
the adapter. Existing ready environments are reused after fresh integrity
verification. Dependencies remain pinned while the parent consumes them;
the acquirer callback only reads this prepared snapshot and never starts
recursive installation while holding a worker slot.

Cancellation propagates to active child operations. A completed dependency is
not deleted merely because its parent was cancelled: its own receipt records
that effect. `side_effect` describes the current operation; inspect its child
receipts for dependency effects. Unknown acquisition/persistence outcomes stay
`unknown`; neither reconnecting nor repeating the same request repeats them.
Interrupted operations require inspection rather than an automatic retry.
Leases of builds and preparations that stopped with the app end at the next
start; leases of installed apps stay. Concurrent operations, archive sizes,
child process execution and metadata all have independent bounds.

Package requirements lock runtime versions separately from provider adapter
versions. Installation resolves exact host target and runtime evidence before
stopping an existing module. SDKs used only to build an application are not
automatically required at installation. Store compatibility metadata is a
signed, digest-bound description of constraints; missing OS/ABI/native
dependency evidence remains unknown, and runtime testing is separate from
successful acquisition or packaging.

`sources.open` imports a signature- and digest-verified package into immutable
sourcegit storage without activating it or requiring a local runtime for its
target. Its `source_availability` distinguishes included project sources,
explicitly omitted sources and unknown legacy completeness. Runtime JavaScript
or frontend files remain readable/editable when present; their presence does
not imply that a missing native project can be rebuilt. Binary assets and
executables remain byte-exact in the captured tree and subsequent checkout.
`manifest.json` retains the complete original package/build contract. A recipe
digest is not a reconstructed host BuildSpec: imported code requires a new
local plan and environment selection. Locally saved planned drafts retain and
bind their actual BuildSpec to their source commit.

Provider availability and native execution must be verified on each target OS;
a pass on one OS does not establish native acceptance on another platform.

## Docker delivery and execution

Docker discovery uses an already installed CLI and the user's effective
daemon selection. Multidex never installs/updates Docker, starts the daemon
or switches contexts. Plans bind the CLI hash, local socket/named pipe,
daemon identity and exact container OS/CPU. Remote engines are visible with
an unsupported reason and cannot be used as an implicit local engine.

The five delivery categories are native Windows/macOS/Linux and Docker
Linux/Windows; each still names its CPU architecture. A Windows shell with
a Linux daemon builds/selects a Linux container target. Native and container
targets can coexist in a QBOX2 package, but a matching native OS label never
proves Docker compatibility. Installation requires fresh selected-daemon
evidence before replacing the current module.

Container image archives are indexed, digest checked and shipped inside
QBOX2 for offline installation. Runtime activation never pulls a mutable
registry tag. The host publishes loopback module ingress, journals exact
ownership before daemon mutations and retains named module data volumes
across stop/update. Unknown cancellation/cleanup outcomes keep their receipt
and mutation lease until reconciled; stopping a Docker CLI is not proof that
its container stopped. Source policy remains include by default, and an
image or executable is never presented as editable project source.

Browser frame SDK and inbound HTTP module APIs retain their existing scoped
permissions. Backend HTTP declarations requiring outbound host-bus calls or
events currently report `container_host_bus_unsupported` before build/install:
the host does not expose its entire API to a container network as a shortcut.
The exact container runtime, volume and resource boundaries are documented in
Dexus ([`dockerclient/README.md`](https://github.com/quardexus/dexus/blob/main/dockerclient/README.md))
and in the [QBOX format](../internal/qdex/QBOX_FORMAT.md). Dexus snapshots each
image archive and, before `docker load`, passes it to the QBOX archive check
that Multidex installs in the embedded engine.

A Linux-daemon result does not establish Windows-container or another CPU's support.
