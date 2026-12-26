# Multidex Application API

An installed module becomes agent-usable by declaring an MDX capability
contract in `manifest.json`. Multidex validates the declaration, derives the
agent and MCP catalogs from it, and routes every invocation through the same
policy, validation, consent, audit, and transport pipeline.

## Addresses and compatibility

HTTP endpoints owned by Multidex use `/api/v1/`, for example
`POST /api/v1/bus/call`, `GET /api/v1/bus/registry`, and
`GET /api/v1/version`. `/api/v1.0/` addresses the same standard and has identical
authorization and behavior. New code and examples use the shorter `/api/v1/`.
The debug API keeps its dedicated listener and access restrictions, with paths
such as `/api/v1/debug/health`; changing the prefix does not expose debug on the
ordinary listener. Private application HTTP routes and external provider APIs
retain their own paths.

Older host addresses, including `/api/bus/*`, `/v1/providers/*`, `/debug/*` and
`/health`, remain aliases. The host dispatches them internally with the original
method, request body and query: a POST is not redirected or replayed. Unknown
API versions receive an API error, not the web shell.

Only legacy entrances project capability discovery as `api:{schema:1,...}` and
provider `proxy_base` as `/v1/providers/<id>`. Both `/api/v1/` and `/api/v1.0/`
return the current list of contracts and `/api/v1/providers/<id>`. Internal
validation always uses the current representation. Signature verification and
signed responses bind the path the peer actually sent, before alias dispatch.
A signed request also names its receiver and an id of its own, and the answer
names that request: neither can be passed on to another device or used twice.
Outgoing peer actions choose a compatible address using read-only discovery;
an error, timeout or redirect never causes that action to be sent to a second
address.

The manifest module `type` (`app`, `tool`, or `skill`) is semantic and
presentation metadata. It does not restrict the API: an App may expose tools
and Skills, and an MDX Skill may compose a public capability belonging to an
App, Tool, or Skill module.

The stable manifest `name` identifies the module; `display_name` is its editable
label. Live installation metadata and archived release summaries have distinct
sources. See [application metadata](module-metadata.md) for update, rollback,
cache, configuration-form and cross-window behavior.

`GET /api/v1/self` returns the calling module's identity using its app token;
query parameters cannot select another module. `version` describes the installed
manifest. When a matching protected activation receipt exists, `package_digest`
contains the SHA-256 of the active signed package, including after rollback.
`latest_version` and `versions` describe the archive and may differ from the
active version. An absent `package_digest` means the active package identity
cannot be proven; consumers requiring that identity must not substitute an
archive, source-tree or executable digest.
Identity reads serialize with installation and activation for that module.
If an operation holds the alias for more than two seconds (or the caller's
shorter deadline expires), the read returns HTTP 503 and can be retried.

## Authoring mental model

The panel agent can request the on-demand `ecosystem` instruction topic for
module boundaries, integration patterns and examples of agent-controlled
workflows. The [architecture guide](agent-architecture.md) introduces the design;
the current `build` topic and the contracts below supply implementation details.
In `tools/8`, `apps.build` accepts a complete optional `api` list, an exact
package `version` (for example `"1.0.0"`), and a package `type` (`app`, `tool`
or `skill`). Package version is independent of `api[0].version: "1.0"`.
A version-only or type-only edit can use `changes: []`
with its verified `base_ref`; omitting type preserves the original. New browser
modules use frame handlers; existing native/server packages can expose HTTP
handlers. Both support declared dependencies, events and composed skills.
Planned QBOX2 edits use the selected provider/profile and captured sources;
legacy Go recipes keep their existing recompilation path. Build SDKs and
destination runtimes are separate prerequisites. New planned packages include
editable sources by default; omission needs an explicit user choice recorded
by the host, and missing legacy source is not reconstructed from a binary.
Older saved modes retain their own instruction and build contracts. See
[application building](agent-building.md).

Choose these independently and in order:

1. `type` chooses the module's presentation group. It does not create an API.
2. The project plan chooses the provider/profile, backend, exact environment,
   native/container OS+CPU targets and source policy. Current tools/8 uses
   `stacks.list`, `projects.plan` and `projects.configure`, then passes the
   ready `plan_ref` and `plan_revision` to stage/build. Stack families are Web,
   JS/TS Node, Go, Python, PHP, .NET, Java/JVM, Rust and C/C++; actual profile
   capabilities are authoritative. A legacy `runtime` recipe is not combined
   with that planned path.
3. `api[0].tools` declares functions implemented by this module's code.
4. `api[0].skills` declares fixed sequential workflows that Multidex executes
   over already public capabilities.

A complex module may have `type:"skill"` and still expose a physical
`api[0].tools` handler. Conversely, an ordinary `type:"app"` may contain
declarative `api[0].skills`. Omit `api` entirely when no agent or app-to-app
integration was requested.

The signed top-level `dependencies` list is a separate package launch contract:
`[{"name":"example-storage","required":true,"min_version":"1.0.0"}]`. Required
packages must be installed at a compatible version before launch; unavailable
optional packages (`required:false`) produce a warning without blocking it.
`api[0].uses` still declares and restricts outgoing capabilities; it does not
implicitly make every integration mandatory and it grants no package-install
permission. Declare both when calling another package. Virtual host services
such as `providers` belong only in `uses`, not in package dependencies. See
[package dependency validation](dex-packaging.md#package-dependencies).

The manifest's `api` is a list of complete contracts, each identified by
`version`, the version of the **Multidex standard** the application implements.
It is independent of the package's top-level `version`. Supported standards are
`1.0` and `1.1` (the shorthand `version: "1"` normalizes to `"1.0"` in the
validated working copy; signed source bytes are never rewritten). Standard
`1.1` adds the optional `console` contract for native terminal interfaces
(`supported`, `mode: "native"`, `renderer: "pseudographic" | "plain"`,
`endpoint`, and `features`). If a list contains both `1.0` and `1.1`, the
runtime selects `1.1`. Unsupported standards, duplicate versions and empty lists
are rejected rather than merged.

Supply the runtime-appropriate transport explicitly, including `http_base` for
HTTP. The host validates declarations and published compatibility; it does not
create handlers. Omit `api` on an edit to preserve it. An explicit list replaces
it in full. Existing signed manifests using a single object and `schema: 1`
remain readable without rewriting their signed bytes. Newly serialized manifests
and current registry responses use the list and `version`; the legacy HTTP
registry projection described above remains available to older consumers.

## Minimal frame application

An application can also own persistent agents through `mdx.agents.ensure()` and
`/api/v1/agent/instances`. These agents use the same engine and tool capabilities
as the main agent, with separate conversations and owner-scoped memory; the
application can [limit their tools](agent-instance-api.md#tool-permissions-and-approvals). The host
restores its default main instance through that same lifecycle. See
[agent instances, files, plans and schedules](agent-instance-api.md) for exact
requests, startup/retry examples and the distinction from application cron.

`mdx.agents.nativeSessions()` lists only external sources assigned to this app
by the host. `mdx.agents.resume({request_id,source_ref,key?})` connects the exact
session without inference or copying earlier provider messages/SQLite data.
Use ordinary `get`/`watch` for Multidex turns from connection onward; no import
progress wait is needed. `native_import` means connection support, while
`native_history:false` means new connections have no copied history. The
legacy `nativeHistory` methods read only a successfully saved older snapshot.
The host supplies any missing workspace when assigning the source; apps
cannot browse other owners' sessions or override a source workspace.

Application-owned dialogs expose the same CLI quota waiting as the main agent.
Use `mdx.agents.quotaSettings(id)` and `mdx.agents.setQuotaSettings(id,
{auto_continue, interval_minutes, expected_revision})` to read/save the durable
preference. Observe `quota_settings` and the current turn's `quota_wait` in the
normal snapshot. The setting authorizes only a transport-confirmed safe
continuation; it never repeats an uncertain tool effect or creates a new message.

```json
{
  "name": "notes",
  "version": "1.0.0",
  "type": "skill",
  "frontend": true,
  "api": [
    {
      "version":"1.0",
      "transport": "frame",
      "tools": [
        {
          "name": "list",
          "title": "List notes",
          "description": "Returns the notes currently stored by this application.",
          "input": {
            "type": "object",
            "additionalProperties": false
          },
          "output": {
            "type": "object",
            "properties": {
              "notes": {
                "type": "array",
                "items": {
                  "type": "string"
                }
              }
            },
            "required": [
              "notes"
            ],
            "additionalProperties": false
          },
          "side_effects": "read",
          "deterministic": true
        }
      ]
    }
  ]
}
```

Multidex injects `window.mdx` before application scripts:

The SDK also applies the shared [native dropdown defaults](native-controls.md)
to ordinary selects while preserving application-owned custom pickers.

```js
mdx.registerTool('list', async () => ({notes: loadNotes()}));

const reply = await mdx.call('calendar', 'create_event', {
  title: 'Review notes'
});
if (!reply.ok) throw new Error(reply.error?.message || 'Calendar call failed');
const event = reply.result;
```

`mdx.call` resolves to the full `{ok, result, error, ...}` envelope. The declared
output schema describes `reply.result`, not the envelope. A `registerTool`
handler returns that raw output value; do not wrap it a second time. Handle an
`ok:false` response and rejected network requests in the calling UI instead of
displaying them as a successful empty result.

For app-to-app calls, add the exact dependency to the caller's declaration:

```json
{
  "uses": [{
    "app": "calendar",
    "tools": ["create_event"],
    "why": "Creates a calendar reminder requested by the user."
  }]
}
```

Platform AI providers and module-owned AI instructions use the reserved
`providers` target.
Remote applications use `peer:<alias>/app:<name>` in the SDK. A module reaches
a paired device only after the user allowed that device, application and tool;
the first call answers `not_granted` and opens the request.

`meta.dedup_key` names one operation for five minutes: a repeat with the same
arguments returns the saved answer, a repeat with other arguments is refused
with `dedup_conflict`. A `dry_run` call never counts as the call it previews.

Frame applications normally answer while open. Set `background:true` to keep
an invisible handler frame loaded, or `start_on_call:true` to load it on the
first invocation.

A module's frame has one owner across shell windows. The window that opened
the module last takes control; frames in other windows lose their credential
and freeze under an "Opened in another window" cover until the user presses
Reload there. With **Allow multiple windows** in the module's settings
(`PUT /api/v1/modules/<name>/windows` with `{"allow_multiple":true}`), every
window keeps its own authenticated frame, the module's frame tools are callable
while any of them is ready, and each tool call is delivered to exactly one
frame: the first that polls the inbox. A frame that closes before completing a
call fails that call with `transport_error` (execution outcome is unknown) and
does not re-dispatch it to another frame. Turning the setting off keeps the most
recently opened frame and freezes the others.

## Theme and language context

Use the existing `multidex:ui:context` v1 signal through `mdx.context`,
`mdx.theme`, `mdx.lang` and `mdx.onContextChange(callback)`. The shell sends the
full current state to all open app frames, including inactive tabs and
background frames, and sends it again after each iframe load. The SDK applies
`html[data-mdx-theme]` and `html.lang` immediately before notifying listeners.
Supply local palettes for `quardex`, `dark` and `light`, bundled translations
and standalone defaults; the SDK does not supply an app's styles or translations.

Read the current supported language catalogue with the injected SDK:

```js
const catalogue = await mdx.languages();
const supportedCodes = catalogue.languages.map(({code}) => code);
```

This read-only method needs no `api.uses` dependency. The result contains
`version: "1.0"`, `languages: [{code, native_name}]`, `count`,
`default_locale: "en"`, `selection_scope: "client"` and `current_locale`.
The language entries come from the same bundled catalogue as the Multidex
language selector. Use the returned codes instead of maintaining an assumed
list; an app requested to support all Multidex languages should supply its
own translations for every returned code.

`mdx.languages()` reads `GET /api/v1/ui/languages` and adds the frame's current
`mdx.context.lang` as `current_locale`, or `null` until context is known.
The HTTP response itself returns `current_locale: null`: language selection
belongs to each client, so the server does not claim a global current locale.
`default_locale` is a fallback, not the selected language. The SDK result is a
snapshot; use `mdx.onContextChange` for subsequent changes.

Agents can discover this built-in platform capability with
`apps.list({query: "language"})`, inspect
`apps.describe({app: "mdx", tool: "languages"})`, then call
`apps.call({app: "mdx", tool: "languages", args: {}})`.
The read capability returns the server catalogue, including the unknown
`current_locale`; it does not require asking the user to enumerate languages.

Subscribe in bootstrap, before mounting components, and explicitly apply the
initial snapshot. A subscription only receives subsequent context changes;
it does not invoke the callback immediately or replay earlier updates.

```js
let uiContext;
function applyContext(next) {
  uiContext = {theme: next.theme || 'quardex', lang: next.lang || 'en'};
  // Update app state now, even when no view is mounted.
  document.documentElement.dataset.mdxTheme = uiContext.theme;
  document.documentElement.lang = uiContext.lang;
}
const unsubscribeContext = mdx.onContextChange(applyContext);
applyContext(mdx.context);
// Later rendering and newly mounted views read uiContext.
```

Apply state and any app-owned theme attributes directly in the callback, even
when the app is hidden or inactive. Do not wait for focus, `visibilitychange`,
a render pass or `requestAnimationFrame`; optional rendering may happen later
using the latest state. Keep the bootstrap subscription for the document's
lifetime, rather than tying it to whichever view is mounted.

The unchanged wire payload is `{type:'multidex:ui:context', v:1, theme, lang}`.
The host posts to the exact frame window with `targetOrigin:'*'` for opaque
sandboxed and isolated frames. The SDK requires `event.source === window.parent`
and rejects `event.origin === 'null'`; do not replace these checks with a
same-origin requirement or accept arbitrary message senders. This is a
names-only context signal, not an app capability call or a credential channel.

## Platform AI agents

A module can use the provider configuration already maintained by Multidex
without receiving provider secrets. Declare only the exact operations needed:

```json
{"uses":[{
  "app":"providers",
  "tools":["list","agent"],
  "why":"Lets the user choose a configured provider and run this module's assistant."
}]}
```

`await mdx.providers()` returns sanitized provider descriptors. API keys and
custom-header values are never present. Its optional `result.current` contains
the main agent's selected `provider`, `model`, `effort`, `revision` and
`updated_at`. This choice includes `api:`, `local:`, `builtin:` and `cli:` routes;
it is independent of the configured HTTP provider list.

Use `providers.current` / `mdx.currentProvider()` to follow the main agent's
visible picker. Declare `{"app":"providers","tools":["current"],"why":"Use the user's chosen AI connection for this module's own agent."}`
in `api[0].uses`. The read returns an ordinary bus envelope; `current_unavailable`
means no choice has been published yet or its preference could not be loaded.
Do not silently pick a different provider. Empty model/effort are intentional
provider defaults, not missing values to replace with another model's choices.

```js
const selected = await mdx.currentProvider();
if (!selected.ok) throw new Error(selected.error?.message || 'No selected AI connection');
const {provider, model, effort} = selected.result;
const instance = await mdx.agents.ensure({key: 'trainer'});
// Generate and persist savedRequestID with this exact body before sending.
const message = {request_id: savedRequestID, text: taskText, provider, model, effort};
await mdx.agents.send(instance.id, message);
```

Read the selection again for a new task that should follow a later picker
change. The admitted request keeps its original route. The module's session
remains owner-scoped: no main-chat history, native resume binding or credentials
are copied. Ready-made agents use the ordinary native-session flow of the
instance API with the selected provider/model/effort. The full dialog API is
documented in [agent-instance-api.md](agent-instance-api.md).

Run one isolated turn through an explicitly configured HTTP provider with a
module-specific system instruction:

```js
const result = await mdx.runAgent({
  provider: 'configured-provider-id',
  model: '',
  instruction: 'Categorize the request and return concise JSON.',
  input: ticketText
});
```

The result contains visible `text`, finish reason, and duration. Credentials
and private reasoning stay inside Multidex. `providers.agent` requires signed
`api[0].uses`, user consent, a capability grant, and a provider-specific inference
grant. Native modules make the same calls through `/api/v1/bus/call`.

Omit `timeout_seconds` for normal inference: the SDK and provider bus do not add
a wall-clock deadline while waiting for a model. A positive value is an explicit
limit for that call; `options.timeout_ms` can impose a separate explicit bus
limit. Caller cancellation still propagates to the provider.

## Persistent module cron

Multidex owns the timer, persistence, and restart recovery. A module declares
the scheduler and every capability a job may invoke:

```json
{"uses":[
  {"app":"cron","tools":["list","put","remove"],"why":"Maintains the refresh schedule."},
  {"app":"weather","tools":["refresh"],"why":"Refreshes cached weather on schedule."}
]}
```

```js
await mdx.cron.put({
  id: 'morning-refresh',
  schedule: '0 8 * * *',
  to: 'weather',
  tool: 'refresh',
  args: {city: 'Almaty'},
  enabled: true
});
```

Schedules accept five-field cron (`minute hour day month weekday`) or
`@every 15m`; intervals below one minute are rejected. Use `mdx.cron.list()`
and `mdx.cron.remove(id)`. An ID is unique within its module. Registering an
unchanged job again, for example at every start, keeps its next run. Jobs are
owned by their creating module, cannot target `cron`, and execute as that module through the normal schemas, signed
dependencies, consent, grants, timeouts, deduplication, and audit path. Missed
occurrences do not replay in a burst. Schedules are removed on uninstall and
stored in the protected `multistor` security tree, never beside the executable.

A tick checks the caller's permissions before starting its target module.
An already running or starting module is reused. Before invoking a physical
tool, the scheduler waits up to 30 seconds for API readiness: native HTTP
targets must report `running` and accept a connection on their allocated
port; frame targets must register the exact requested handler in their current
session. This check also applies to targets that were already running.
The connected Multidex shell loads a running frontend in the background,
without selecting a tab; frame APIs require that shell to be connected.

Startup failures are recorded as `start_failed`, including a native target
whose process exits before it accepts connections (with the host's exit error,
never the module's output); readiness failures as `start_not_ready`, including
the last native connection error when available.
Removing, disabling, or changing the job while its target starts prevents the
old tick from being submitted. Once ready, the scheduler invokes the tool
once through the normal App Bus policy checks. A failed tick is not retried;
the next occurrence runs on schedule. Virtual services and declarative skills
retain their normal App Bus execution paths.

For a timed AI call, target `providers.agent` and put `provider`, `model`,
`instruction`, `input`, and optional `timeout_seconds` in `args`; declare both
`cron.put` and `providers.agent` in `api[0].uses`. Scheduled provider inference also
waits for its result without the ordinary cron execution deadline; closing the
scheduler cancels its in-flight calls.

## Declarative Skills

`api[0].tools` are physical handlers implemented by a module. `api[0].skills` are
sequential workflows executed by Multidex over those same public
capabilities. They are separate in the manifest even though MCP projects both
as callable tools because that is MCP's generic term.

This Skill reads a note from an ordinary App module and passes it to a
capability exposed by another module:

```json
{
  "api": [
    {
      "version":"1.0",
      "transport": "frame",
      "tools": [],
      "skills": [
        {
          "name": "summarize_note",
          "title": "Summarize a note",
          "description": "Loads a selected note and returns its concise summary.",
          "input": {
            "type": "object",
            "properties": {
              "id": {
                "type": "string"
              }
            },
            "required": [
              "id"
            ],
            "additionalProperties": false
          },
          "output": {
            "type": "object",
            "properties": {
              "summary": {
                "type": "string"
              }
            },
            "required": [
              "summary"
            ],
            "additionalProperties": false
          },
          "side_effects": "read",
          "steps": [
            {
              "id": "load",
              "app": "notes",
              "capability": "get",
              "args": {
                "id": {
                  "$from": "$input.id"
                }
              }
            },
            {
              "id": "summarize",
              "app": "writer",
              "capability": "summarize",
              "args": {
                "text": {
                  "$from": "$steps.load.result.text"
                }
              }
            }
          ],
          "result": {
            "summary": {
              "$from": "$steps.summarize.result.summary"
            }
          }
        }
      ],
      "uses": [
        {
          "app": "notes",
          "tools": [
            "get"
          ],
          "why": "Loads the note selected by the user."
        },
        {
          "app": "writer",
          "tools": [
            "summarize"
          ],
          "why": "Produces the requested summary."
        }
      ]
    }
  ]
}
```

Skill rules in `mdx/1`:

- One Skill contains 1–16 steps and runs them in declaration order.
- `app` is the target module name and `capability` may resolve to a physical
  tool or another Skill. The target module's semantic type is irrelevant.
- Cross-module steps require the exact capability in `api[0].uses`; a wildcard
  never satisfies a Skill dependency. Same-module tools and Skills may be
  composed directly.
- An exact `{"$from":"..."}` object is the only dynamic mapping form.
  References may read `$input`, or the result of an earlier step through
  `$steps.<id>.result`. There is no expression or script evaluation.
- The declared `side_effects` may not be safer than any component. Component
  confirmation requirements are aggregated into one outer approval.
- Mutating components must currently declare `idempotent:true`; compensation,
  branching and parallel execution are reserved for a later protocol version.
- Every component still passes through the normal bus, schemas, grants,
  consent checks, deduplication and audit journal. Skills cannot call private
  module ports or bypass `mdx/1`.
- `result` is another safe template. When omitted, the last step result is the
  Skill result.

## Native HTTP application

Native modules receive fresh process-scoped values on every start:

- `MULTIDEX_URL`
- `MULTIDEX_APP_NAME`
- `MULTIDEX_APP_TOKEN`
- `MULTIDEX_BUS_TOKEN`
- `MULTIDEX_APP_DATA_DIR`
- `MULTIDEX_APP_RUNTIME_DIR`
- `MULTIDEX_APP_STATE_DIR` (compatibility alias for `MULTIDEX_APP_DATA_DIR`)

Never log or forward these values. For each declared tool, expose
`POST /<http_base>/<tool>`, require the exact `X-Multidex-Bus-Token`, accept
the MDX envelope, and return either:

```json
{"ok": true, "result": {}}
```

or:

```json
{"ok": false, "error": {"code": "tool_error", "message": "Safe explanation"}}
```

A valid declaration and successful compilation do not establish runtime
readiness. Verify the installed public calls through the application bus.

Outgoing calls go only to `${MULTIDEX_URL}/api/v1/bus/call` with
`X-Multidex-App-Token`; applications must not call a neighboring module port
directly.

That native-process callback URL is not injected into a Docker container.
The current container executor supports inbound scoped HTTP module APIs and
the browser frame SDK, but backend HTTP declarations requiring outbound
host-bus `uses` or events fail before build/install with
`container_host_bus_unsupported`. There is no host-wide callback listener or
direct-neighbor-port bypass. API `confirm:true` and module-to-module grants
remain unchanged for supported transports.

A server module is reached through `/v1/<app-name>/`. Its frontend must call its
own backend with relative URLs such as `fetch('api/records')`; a leading slash
in `fetch('/api/records')` addresses the Multidex host instead. Serve on the
assigned `PORT`, reachable through `127.0.0.1`; a loopback-only listener is
supported for native processes. A container listens on its internal interface
(`0.0.0.0`) at the signed container port; the host publishes only loopback
ingress and still exposes the same module-relative browser URLs.

For new server modules, expose canonical `GET /health` at the backend root,
serve the frontend at `/`, and keep application-specific HTTP methods under
`/api/...`. Managed GUI startup probes the proxied `/api/version`, `/health`,
then `/api/health` in that compatibility order for legacy GUI startup; a 2xx response signals readiness.
New QBOX2 HTTP launches record canonical `/health` in their signed readiness
contract, independently of those older GUI fallback probes.
Existing `/api/version` and `/api/health` handlers remain supported. Return 503 while
initialization prevents the UI/API from serving requests. An open port or an
unrelated endpoint does not satisfy this check; a failed startup wait can stop
the attempted module start. These private app routes are separate from declared
MDX bus tools and the engine-only `/_dexus/init` control channel. Init delivery
is conditional on configured parameters and requires its own token validation;
it is not the GUI readiness probe. The shared, model-delivered
[shared build and HTTP contract](../internal/agent/instructions/build-v8.md)
cover module-relative URLs, document query parameters and authenticated init.

For native processes, persistent databases, settings and other user-owned module state belong below
`MULTIDEX_APP_DATA_DIR`. In a portable installation it resolves to
`multistor/apps/data/<module>`, outside the signed installed payload and is
preserved across module updates. Disposable caches, scratch files and
process-lifetime state belong below `MULTIDEX_APP_RUNTIME_DIR`, which resolves
to `multistor/runtime/apps/<module>`. Modules must create the subdirectories
they need and must not derive either location from their executable path.

`MULTIDEX_APP_STATE_DIR` exists for modules written before the data/runtime
split. It deliberately points to the durable data directory, never to the
disposable runtime directory.

Container state instead uses the declared container `data_path` backed by a
module-owned named volume. It survives stop/update and is bound to the host's
protected module OriginID, so another publisher or a new installation under
the same alias does not inherit it. The container receives no host filesystem
paths. See [environment operations](DEVELOPMENT_ENVIRONMENTS.md).

## Time budgets

`timeout_ms` on a Tool or Skill is the total MDX call safety ceiling, not an
idle timeout and not the lifetime of the module. Fast Tools default to 10
seconds; Skills default to five minutes. Either may declare up to one hour.
Longer work should use separate start/status/cancel capabilities.

When a generated Tool exposes a top-level integer `timeout_ms` input, the
builder automatically makes the MDX handler budget at least five seconds
longer than that input schema's maximum. Thus an HTTP request allowed to run
for 300 seconds is not prematurely cancelled by a 60-second transport limit.

## Discovery and control surfaces

An unavailable Skill may include optional
`blocked_dependency: {app, capability, reason}` identifying its first blocking
dependency. Nested Skills preserve the underlying dependency identity.
`apps.describe` includes this on the affected Skill; `apps.list` includes it
only when that dependency belongs to the first unavailable capability reported
by the app's `reason`. Healthy Skills omit it. This is diagnostic information;
it does not start a dependency or grant access, and existing reason codes remain
unchanged.

- Panel agent: `apps.list`, `apps.describe`, then
  `apps.call` with the exact `app`, `tool` and declared `args`. In modes
  `tools/2` through `tools/8`, inventory includes apps without an API and reports
  `api_status` (`declared`, `none`, `invalid`); those apps have an empty index.
  MCP and app-bus discovery still list declared API capabilities.
- External agents: Streamable HTTP MCP on the dedicated, explicitly enabled
  MCP port, normally `/mcp`. The main application API port no longer serves
  MCP. Official revision `2026-07-28` and legacy 2025 clients share the same
  enabled rights and native adapters; use the advertised transport contract
  in [MCP module development](mcp-module-development.md). Capability names are
  `<app>__<capability>`; `_meta["mdx/kind"]` distinguishes `tool` from
  `skill`.
- Application SDK: `mdx.registry()`, `mdx.call()`, `mdx.emit()`, and
  `mdx.on(pattern, handler)`. Event patterns are `*`, `<app>.*`, or
  `<app>.<event>`; the handler receives `{seq, at, from, event, payload}`.
  `mdx.on()` returns an unsubscribe function. Events are best-effort
  notifications; read current state through a Tool when missed notifications
  would matter.
- A cross-app event consumer needs `api[0].uses` for the emitter even if it
  exposes no Tools. Declare a real Tool/Skill name or `tools:["*"]`; an
  event name is not a capability name. For example, an event-only web UI can
  use `{"api":[{"version":"1.0","transport":"frame","tools":[],"uses":[{"app":"source-app","tools":["*"],"why":"Receive this app's published events."}]}]}`.
  Event visibility follows this declaration; it does not grant write calls.
- Native apps: the same `/api/v1/bus/*` routes with the process app token.
- Paired peers: signed `/api/v1/p2p/bus/*`; physical-tool export is
  deny-by-default per peer, app, and tool. Declarative Skills remain local in
  `mdx/1` until aggregate peer grants have their own UI.

## Policy and safety

`bus.policy_mode` is `open`, `declared`, or `grants` (default `declared`; an
unrecognized value is normalized to `declared`).
`require_grant` is a receiver veto for app callers. A signature proves package
authorship, not permission: declared write dependencies remain
`pending_consent` until approved in the Permissions window. The engine table
keeps separate API and Permissions buttons; the latter is always available and
counts only requests awaiting a decision. API describes exposed capabilities;
Permissions contains declared dependencies, consent decisions, explicit access
grants and one-time action approvals. Explicitly confirmed methods use a
server-held, expiring, one-shot plan and trusted UI approval. Destructive effects
alone do not require a plan for local app callers or the host-identified main
agent; other local agent/UI callers retain their existing destructive plans.

The administrative `GET /api/v1/bus/permissions` returns `policy_mode`,
`consents`, saved `grants`, pending `grant_requests`, and `plans`. This is a
trusted shell surface, not a capability exposed to installed applications.
`bus_permissions_changed` and the existing request events trigger a fresh read;
the shell also reconciles after reconnecting. A pending grant request has a
server-issued `request_id`, exact `principal`/`app`/`tool`, and expiry. A decision
on that request includes `request_id` in `PUT /api/v1/bus/grants`; the host
rejects a stale request or changed identity. Pending requests live in the host
process, while saved consent and grant decisions survive restarts.
Saved provider grants include current provider/model, destination and budget
details. A changed provider fingerprint or caller identity makes the old grant
unavailable for enabling; it can still be revoked.

As of Multidex 0.7.120, this snapshot also includes `bundles` and
`bundle_decisions`. Each application bundle contains `app`, `title`, `version`,
`signed`, `policy_mode`, an opaque `revision`, exact `items`, and `blocked` rows.
The host collects undecided concrete capabilities from the current `api.uses`
declaration before the first call, plus current app-owned grant requests.
An item identifies `kind` (`consent` or `grant`), caller/principal, target `app`,
`tool`, effects, and optional `request_id`/provider details. Wildcard read
declarations are expanded only to current concrete read tools. Existing allow
and deny decisions remain individually manageable through the previous APIs.

The trusted shell submits one decision with
`POST /api/v1/bus/permissions/batch` and JSON
`{"app":"example","revision":"<opaque revision>","allow":true}`.
The host recomputes the complete requested set; clients cannot substitute or
append tuples. A changed package receipt, supplier/install lineage, manifest,
version, target contract, policy, pending request or existing decision returns
HTTP 409 without applying any part of the batch. Refresh and review the new
bundle; do not automatically retry it with a new revision. Runtime-scoped
provider inference requires a current provider-specific fingerprint request.
Blocked rows explain `runtime_scope_required`, `unsigned_caller`,
`undeclared_capability` or `unavailable_capability`. As of Multidex 0.7.122,
local app-to-app destructive methods use the same declared permissions and
grants as other methods. Their effects do not add a host prohibition or an
implicit operation plan after access is granted. The target module checks
resource ownership and sharing using the trusted caller identity. The
host-identified main agent has method access without a module grant or an
implicit destructive-action plan. Explicit `confirm: true` contracts still
require a trusted UI plan; one-time plans are outside this batch API. Remote
peer exports retain their separate destructive-call restriction.

Consent, grant and pending-grant views return an explicit `policy_blocked`
boolean. Clients use that host verdict rather than infer blocking from
`side_effects`. A saved allow decision remains revocable even if a later host
policy or target change prevents execution.

Success returns `{"ok":true,"decision":{...},"snapshot":{...}}`. The decision
contains `app`, `revision`, `allow`, `decided_at`, and `count`. Consent/grant
changes and this receipt share one atomic protected-store commit. The latest
64 receipts survive restart and appear in `bundle_decisions`. After an unknown
HTTP result, read the snapshot and match the exact app/revision/allow receipt;
absence is not proof of failure. Repeating an acknowledged revision returns
its historical receipt without reapplying rights, including after revocation.
Current individual decisions remain authoritative. A permission bundle does
not expand to future tools or new permissions introduced by package changes,
and it never dispatches the original application action. Existing per-tool
consent/grant APIs remain compatible and use the
same protected persistence. Legacy protected grants/consents are imported once;
an invalid existing unified snapshot fails closed instead of reimporting them.
After the unified snapshot is committed, old protected authority files are
backed up as `.pre-permission-snapshot-v1.bak` and replaced by empty arrays before
the bus starts. Startup repeats any interrupted retirement. This prevents an
older host from resurrecting rights subsequently revoked in the unified store;
it does not restore old permissions automatically during a downgrade.

Approval plans include their trusted `principal` and `trace_id`. Each blocked
grant, action approval or declared-consent attempt emits a request notice with
a fresh `notice_id`; duplicate delivery of that notice does not reopen the
popup. The shell verifies the current request, then opens the centered
Permissions window with Allow and Deny. Permission cards are not shown in chat.
Only an unexpired `issued` plan is actionable; approved or denied plans do not
count as pending. The existing consent, grant and plan decision routes change
authorization only;
neither closing the window nor displaying a request dispatches an action, and
approval does not automatically repeat the original call.

As of Multidex 0.7.7, panel-agent `tools/8` calls local HTTP and frame capabilities
and composed skills, including ordinary writes. As of 0.7.122, the
host-identified main agent has direct method access; explicitly confirmed
methods still require trusted UI approval. `apps.call` accepts the issued
`plan_id` to resume an approved action. That approval ID is distinct from the
project build's `plan_ref`/`plan_revision`. Planned multi-stack QBOX2 builds,
legacy QBOX1 builds and conditional installs are available through their
advertised contracts. DOM interaction uses
the exact observed live window and generation across installed apps. Historical
conversation modes retain their earlier boundaries. App/peer grants, dependencies
and consent remain enforced. The old
`bus.agent_write_policy` setting is accepted only for configuration migration,
has no effect, and is omitted the next time settings are saved.

Arguments and results are validated against the strict `mdx/1` schema
profile. Breaking changes to existing tool or Skill inputs, outputs, effects,
workflow graphs, events, or names are rejected during upgrade; add a new
versioned capability name instead.

Read-only Skills may repair step argument and result bindings in place when
the old and new declarations both specify `side_effects: "read"`, the public
schemas remain compatible, and the ordered step IDs, apps, and capabilities
stay identical. Changing the called graph still requires a versioned name;
write workflows retain the stricter unchanged-bindings rule. This permits an
implementation repair without asserting that every same-schema read returns
semantically equivalent data.

The audit journal stores sizes and truncated hashes by default. The separate
payload-free seed set preserves observed app-to-app triples for safe policy
migration and is removed with the app.
