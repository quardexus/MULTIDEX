# MCP module development

Enable a dedicated **MCP port** in Multidex settings and use the displayed
Streamable HTTP URL. The port is empty and disabled by default. This connection
supports the operations enabled by its MCP rights, including creating,
inspecting, editing, installing and testing application packages. Native
targets execute as host processes; this interface is not a sandbox for
untrusted package code.

The shared `build`/`environments` topics describe the current planned QBOX2
workflow for nine stack families: Web, JS/TS Node, Go, Python, PHP, .NET,
Java/JVM, Rust and C/C++. Discover actual provider profiles, supported targets
and available SDKs with `stacks.list`; do not infer support from a stack name
or the client's PATH. `projects.plan`, `projects.configure` and
`projects.status` share the native agent and GUI's owner-scoped plan. A ready
`plan_ref` and exact `plan_revision` bind `apps.stage`/`apps.build` to its
selected environment, targets and source policy.

Profile-controlled dependency handling includes locked npm without lifecycle
scripts, hashed Python wheels, locked .NET/Cargo builds and the documented
plain-Java/CMake profiles. It is not arbitrary model-supplied shell execution,
though native builds for .NET, Rust, C/C++, Maven, Gradle and custom adapters
can execute project build scripts on the host and require `install` in addition
to `development` over MCP.
Read the selected `stacks/<id>` instructions for restrictions. Sources default
to included; omission requires the user's explicit recorded source choice.
Legacy no-plan Go/Node QBOX1 recipes and frozen tools/3–7 stay compatible.

Native Windows/macOS/Linux and Docker Linux/Windows targets name their exact
CPU. Docker is detected only, never installed, started or switched by this
workflow. Offline image archives are verified inside QBOX2. Backend HTTP
host-bus uses/events currently fail before build/install with an explicit
unsupported capability; frame SDK and inbound HTTP APIs retain their normal
permissions. See [environment operations](DEVELOPMENT_ENVIRONMENTS.md).

The displayed `/mcp` URL remains the normal connection address. The bare MCP
port URL also works: exact path `/` calls the same POST, SSE and DELETE
handlers directly, with the same protocol rules and no HTTP redirect. Unknown paths
return 404.

The endpoint supports official MCP revision `2026-07-28` and legacy revisions
`2025-03-26`, `2025-06-18` and `2025-11-25`. Legacy clients use `initialize`
and retain their session. Modern requests have no session/initialize handshake:
they use the protocol fields from a current SDK and optional `server/discover`.
Modern subscriptions are POST streams; there is no legacy GET event stream or
event replay. This is not a custom Multidex MCP version. The Tasks extension
is not advertised; inspect the ordinary durable operation tools instead.

The eight rights are `read`, `development`, `app_api`, `app_ui`, `install`,
`main_agent`, `host_control` and `maintenance`. All eight default to enabled,
while the MCP port remains empty and disabled. Explicitly saved opt-outs are
preserved, including the legacy module API opt-out.
The module API right includes frame capabilities. A capability with explicit
`confirm:true` still requires trusted user confirmation even when its MCP
right is enabled. Permissions for calls between installed modules remain
separate.

`main_agent` permits communicating with the main agent and delegating tasks.
Delegated work follows the native agent's own permissions and confirmation
requirements. The other MCP rights constrain direct MCP calls, not the tools
used by that delegated workflow.
`main_agent.call` exposes the advertised `list`, `get`, `send`, `request`,
`text`, `stop`, `catalog` and `models` actions. `host.call` separates settings/module lifecycle
actions (`host_control`) from signed update/shutdown actions (`maintenance`).
There is no standalone restart action; a signed update may restart the host.
Both use `{action, arguments}`; the advertised `action_schemas` extension
contains the exact arguments for each action. A send uses an observed main
session, retains an active turn, and returns a native request identifier to
follow until the agent finishes. Saved MCP outcomes and native model turns
are separate stages of the workflow.

Existing clients using `/api/v1/mcp` on the main application API port must move
to the dedicated MCP port and its displayed URL. That listener accepts `/`,
`/mcp` and `/api/v1/mcp`; the main application API no longer serves MCP. Package
authoring documents are unchanged by this transport migration.

Read the server's `mdx://development/getting-started` resource or the
`mdx-development` prompt after connecting. The exact embedded transport guide
lives in [the MCP guide](../internal/api/mcp_docs/getting-started.md).

Standard MCP clients use `development__call` with ordinary arguments
`tool`, `arguments` and a stable `request_id`. It forwards the same native
actions without custom MCP metadata. `development__status`, `development__wait`
and `development__list` recover the original outcome after a pending response
or disconnect; `development__cancel` requests cancellation. A disconnect itself
does not cancel accepted work. Advanced clients may still
use the direct aliases with their documented metadata.

Use `development__workspace` with no arguments to obtain a private workspace
credential, or with `resume_credential` after reconnecting to restore the
same workspace. Legacy and modern clients can resume the same credential.
Modern requests must pass `workspace_credential` explicitly on each operation
wrapper call; there is no ambient connection binding. Keep it only in private
client or task context, never in user reports or shared sources. A workspace
change does not cancel or move operations already accepted by the previous
workspace. Client names and JSON-RPC IDs do not grant workspace ownership.

Modern clients advertising form elicitation can receive an official
`input_required` build-choice round trip. Continue with the exact opaque
`requestState` and user answers; clients without forms use the ordinary
`projects.configure` action and current revision. A project plan is separate
from an API approval `plan_id`; neither grants its own confirmation. Pending
environment operations have their own `operation_id`: a completed outer MCP
call is not proof that SDK preparation or a model turn completed.

Package-authoring documents are not copied into this manual. MCP resource
`mdx://development/instructions/<topic>` and tool `instructions__read` use the
same [runtime instruction reader](../internal/agent/instructions_module_development.go)
as the built-in agent. Their returned bodies, generated contracts, versions and
SHA-256 fingerprints match. Start with `create` or `edit` and load the linked
authoring topics needed for the task.

The connected tool list remains the execution authority: native examples use
native action names; the transport guide maps the supported actions to MCP
calls. Documentation does not grant rights that are disabled for this
connection.

The legacy initialize response includes read-only `mdx/result_review_enabled` metadata
when that preference can be read. Apply it using the shared native build
workflow; explicit user requests for runtime verification still apply.
