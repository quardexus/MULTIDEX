# Multidex HTTP, SSE, MCP & SDK API Reference

This document catalogs the HTTP endpoints, Server-Sent Events (SSE) streams, MCP server interface, and injected Application UI SDK (`window.mdx`) exposed by the Multidex host (`internal/api/` and `internal/web/webapp/js/sdk/multidex-app.js`).

> For deep-dive specifications of individual subsystems, see:
> - [Application API (`APP_API.md`)](APP_API.md) — package manifest API declarations, capability calls, and app-side contracts
> - [Agent Instance API (`agent-instance-api.md`)](agent-instance-api.md) — module-owned agent instances, native resume, and history
> - [MCP Module Development (`mcp-module-development.md`)](mcp-module-development.md) — MCP development workflow, revisions, and workspace model
> - [Module Groups API (`MODULE_GROUPS_API.md`)](MODULE_GROUPS_API.md) — custom library group schemas
> - [Debug UI (`debug-ui.md`)](debug-ui.md) · [Debug Bus (`debug-bus.md`)](debug-bus.md) · [Download Receipts (`debug-downloads.md`)](debug-downloads.md)

---

## Table of Contents

1. [Base URL, Binding & Authentication](#1-base-url-binding--authentication)
2. [Host Status, Settings, Updates & UI Preferences](#2-host-status-settings-updates--ui-preferences)
3. [Modules, Versions, Groups & App Proxy](#3-modules-versions-groups--app-proxy)
4. [Capability Bus, Permissions & Approvals](#4-capability-bus-permissions--approvals)
5. [MCP Server API](#5-mcp-server-api)
6. [AI Agent, Providers, Conversations & Instances](#6-ai-agent-providers-conversations--instances)
7. [Development Stacks & Project Plans](#7-development-stacks--project-plans)
8. [Remote Store & P2P Sharing](#8-remote-store--p2p-sharing)
9. [Security, Secrets & Optional Profile](#9-security-secrets--optional-profile)
10. [SSE Event Streams](#10-sse-event-streams)
11. [Debug API (Opt-In)](#11-debug-api-opt-in)
12. [Application UI SDK (`window.mdx`)](#12-application-ui-sdk-windowmdx)

---

## 1. Base URL, Binding & Authentication

- **Default Base URL**: `http://127.0.0.1:8000` (port from `multistor/security/multidex-config.v2.json`, advancing to the next free port when occupied).
- **Loopback Default**: when **Only localhost** (`only_localhost: true`) is active, Multidex listens strictly on `127.0.0.1`.
- **Content Format**: JSON (`Content-Type: application/json`) for request/response payloads unless noted (file uploads use `multipart/form-data`, archive downloads return `application/octet-stream`, streams return `text/event-stream`).

### Authentication Surfaces

| Client Type | Mechanism |
| --- | --- |
| **Localhost shell / CLI** | Direct loopback access when `MULTIDEX_ADMIN_TOKEN` is unset (or unlocked session). |
| **Remote / LAN / Tunnel admin** | Set `MULTIDEX_ADMIN_TOKEN` before launch. Authenticate via `Authorization: Bearer <token>`, or unlock a browser session via `POST /api/v1/auth/session` (sets `multidex_session` + `multidex_csrf` cookies; mutating browser requests must echo `X-Multidex-CSRF`). Reverse-proxied/tunneled traffic is rejected unless `MULTIDEX_ADMIN_TOKEN` is configured. |
| **Installed Application (Backend or Iframe)** | Scoped capability token in header `X-Multidex-App-Token: <token>`. Iframes receive a short-lived frame capability automatically renewed by `window.mdx`; backend processes receive their module token in the environment. |
| **MCP Clients** | On `127.0.0.1`, or on the local network when **Only localhost** is off; the admin token, when set, is required there too. Session-based MCP clients pass `Mcp-Session-Id` returned by `initialize`. Capabilities are gated by the 8 operator permission toggles. |

### Admin Session Endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/auth/session` | Inspect current remote/admin authentication state |
| `POST` | `/api/v1/auth/session` | Exchange `MULTIDEX_ADMIN_TOKEN` for `multidex_session` + `multidex_csrf` cookies |
| `DELETE` | `/api/v1/auth/session` | End current admin browser session |

---

## 2. Host Status, Settings, Updates & UI Preferences

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/health` | Liveness and readiness check |
| `GET` | `/api/v1/status` | Host runtime status and installed module list |
| `GET` | `/api/v1/version` | Multidex version, platform, and `update_package` type |
| `GET` | `/api/v1/settings` | Read host settings (`only_localhost`, `debug_port`, `mcp_port`, `mcp_permissions`, `bus_policy_mode`, `close_to_tray`, `autostart_modules`, etc.) — never returns raw secrets |
| `PUT` | `/api/v1/settings` | Update host settings |
| `GET` | `/api/v1/ui/preferences` | Read shell UI preferences (theme, language, layout state) |
| `PUT` | `/api/v1/ui/preferences` | Save shell UI preferences |
| `GET` | `/api/v1/ui/languages` | List all 20 bundled UI locales and metadata |
| `GET` | `/api/v1/update` | Check cached self-update status, available version, release notes, and download progress |
| `POST` | `/api/v1/update` | Start downloading and applying the available signed Multidex self-update |
| `POST` | `/api/v1/update/cancel` | Cancel an in-progress self-update download |
| `GET` | `/api/v1/schedules` | List scheduled tasks across conversations and applications |
| `GET` | `/api/v1/schedules/runs` | List recent scheduled task execution runs |
| `DELETE` | `/api/v1/schedules/item` | Delete a scheduled task by query/body identifier |

---

## 3. Modules, Versions, Groups & App Proxy

### Module Lifecycle & Configuration

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/modules` | List installed modules with status, version, port, PID, type, group, and manifest summary |
| `POST` | `/api/v1/modules/install` | Install a signed `.qbox` (or `.qdex`) archive (`multipart/form-data`), with optional author-trust and execution-target confirmation |
| `DELETE` | `/api/v1/modules/{name}` | Stop and uninstall a module (`?delete_data=true` optionally removes durable app data) |
| `POST` | `/api/v1/modules/{name}/start` | Start a stopped module (verifying required package dependencies) |
| `POST` | `/api/v1/modules/{name}/stop` | Stop a running module (process tree or container) |
| `PUT` | `/api/v1/modules/{name}/autostart` | Toggle module autostart on engine startup |
| `GET` | `/api/v1/modules/{name}/logs` | Fetch captured stdout/stderr logs for a module |
| `GET` | `/api/v1/modules/{name}/console` | Tell whether the module has a console interface of its own and how to open it |
| `GET` | `/api/v1/modules/{name}/config` | Read module launch config (command, args, working dir, env, secret-env key names only) |
| `PUT` | `/api/v1/modules/{name}/config` | Update module launch config and write-only secret environment variables |
| `GET` | `/api/v1/modules/{name}/execution` | Inspect available packaged execution targets (native/Docker) and active target |
| `PUT` | `/api/v1/modules/{name}/execution` | Switch execution target by reinstalling from the active signed package |
| `PUT` | `/api/v1/modules/{name}/group` | Assign module to a custom or system Library group |
| `GET` | `/api/v1/modules/{name}/windows` | Read multi-window policy for a module |
| `PUT` | `/api/v1/modules/{name}/windows` | Toggle multi-window support for a module |

### Archived Module Versions

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/modules/{name}/versions` | List locally archived `.qbox` versions (active flag, channel, size, timestamp) |
| `POST` | `/api/v1/modules/{name}/versions/{version}/activate` | Verify and activate a specific archived version (preserves config) |
| `GET` | `/api/v1/modules/{name}/versions/{version}/download` | Download the signed `.qbox` archive for a specific version |
| `DELETE` | `/api/v1/modules/{name}/versions/{version}` | Delete an inactive archived version |
| `GET` | `/api/v1/modules/{name}/versions/prune` | Preview which inactive versions would be pruned vs. kept |
| `POST` | `/api/v1/modules/{name}/versions/prune` | Execute bulk pruning of older archived versions |

### Module Groups & Frame / Self Endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/module-groups` | List system and custom Library groups |
| `POST` | `/api/v1/module-groups` | Create a custom Library group |
| `GET` | `/api/v1/module-groups/{id}` | Get a single group |
| `PUT` | `/api/v1/module-groups/{id}` | Rename or update a custom group |
| `DELETE` | `/api/v1/module-groups/{id}` | Delete a custom group |
| `POST` | `/api/v1/app-frames/{name}/capability` | Issue or renew a scoped iframe capability token (shell internal) |
| `DELETE` | `/api/v1/app-frames/{name}/capability` | Revoke an iframe capability token |
| `GET` | `/api/v1/self` | Inspect caller's own module identity (`X-Multidex-App-Token`) |
| `DELETE` | `/api/v1/self/frame` | Release caller's own frame session on `pagehide` |
| `POST` | `/api/v1/self/restart` | Request restart of caller's own module |
| `POST` | `/api/v1/self/versions/{version}/activate` | Request self-activation of another archived version of caller's module |
| `ANY` | `/v1/{name}/...` | Reverse proxy to running module `{name}` (static or HTTP backend), injecting `window.mdx` into HTML documents |

---

## 4. Capability Bus, Permissions & Approvals

The capability bus (`internal/appbus`) routes structured tool calls, UI-frame handlers, and events between modules, the shell, the built-in AI agent, and MCP clients.

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/bus/registry` | List registered modules, virtual platform targets (`providers`, `cron`, `mdx`), declared tools, skills, and events |
| `POST` | `/api/v1/bus/call` | Invoke a capability: `{"to":"<app>","tool":"<tool>","args":{...},"timeout_ms":30000,"meta":{"dedup_key":"...","plan_id":"...","dry_run":false}}` |
| `POST` | `/api/v1/bus/emit` | Emit an application event (`{"event":"<name>","payload":{...}}`) |
| `GET` | `/api/v1/bus/stream` | SSE stream of `bus_event` notifications (inbound UI-frame tool calls are delivered through `/api/v1/bus/inbox`) |
| `POST` | `/api/v1/bus/ready` | Announce that an application frame is ready to handle UI-registered tools |
| `DELETE` | `/api/v1/bus/ready` | Withdraw frame tool readiness |
| `GET` | `/api/v1/bus/inbox` | Poll pending tool calls targeted at the caller's frame/backend |
| `POST` | `/api/v1/bus/inbox/ack` | Acknowledge delivery of an inbox item |
| `POST` | `/api/v1/bus/results/{id}` | Submit execution result for a dispatched tool invocation `{id}` |
| `GET` | `/api/v1/bus/journal` | Read recent capability bus audit journal entries |
| `GET` | `/api/v1/bus/permissions` | Inspect declared permissions, saved grants, consents, and pending requests |
| `POST` | `/api/v1/bus/permissions/batch` | Approve or deny multiple permission requests in one batch |
| `GET` | `/api/v1/bus/grants` | List saved app-to-app grants |
| `PUT` | `/api/v1/bus/grants` | Update saved app-to-app grants |
| `GET` | `/api/v1/bus/consents` | List saved write-call consents |
| `PUT` | `/api/v1/bus/consents` | Update saved write-call consents |
| `GET` | `/api/v1/bus/seed` | Read seeded/default bus permission rules |
| `GET` | `/api/v1/bus/approvals` | List pending one-time `confirm: true` action approvals |
| `POST` | `/api/v1/bus/approvals/{id}` | Approve or deny a pending one-time action approval (human operator only) |

---

## 5. MCP Server API

Multidex exposes a **Model Context Protocol (MCP)** server over Streamable HTTP:

- **Dedicated MCP Listener** (configured via **Settings → MCP port**; it listens on `127.0.0.1`, and on every interface when **Only localhost** is off): accepts `POST`, `GET`, and `DELETE` on `/mcp`, `/api/v1/mcp`, and `/`. The main host port does not serve MCP.
- **Supported Revisions**: `2025-03-26`, `2025-06-18`, `2025-11-25`, and `2026-07-28`.

### JSON-RPC Methods

| Method | Description |
| --- | --- |
| `initialize` | Negotiate protocol version, capabilities, and `Mcp-Session-Id` (for 2025 sessions) |
| `ping` | Keepalive check |
| `tools/list` | Enumerate tools permitted by the active 8 operator permission toggles |
| `tools/call` | Execute a permitted tool (native actions, installed module tools, UI frame calls, host/agent actions) |
| `resources/list` | List instruction catalog URIs, workspace snapshot, and eligible read-only module tools |
| `resources/read` | Read `mdx://development/getting-started`, `mdx://development/instructions/<topic>`, `mdx://development/workspace-snapshot`, or `mdx://apps/<app>/<tool>` |
| `prompts/list` | List built-in prompts (`mdx-apps`, `mdx-development`, `mdx-features`) |
| `prompts/get` | Render a prompt template with current host context |

### Exposed MCP Tool Families & Permission Mapping

| Tool Family | Required Permission | Purpose |
| --- | --- | --- |
| `instructions__read`, `apps__list`, `apps__describe`, `sources__list/read/search/versions`, `stacks__list`, `projects__status`, `development__status/wait/list` | `read` | Documentation, discovery, source reads, environment catalogue, and owned plan/operation status |
| `sources__open`, `apps__stage`, `apps__dependencies`, `apps__build`, `apps__build_status`, `projects__plan/configure`, `stacks__probe/attach/cancel`, `development__workspace/call/cancel` | `development` | Package sources, drafts, builds, project configuration, and environment probe/attach/cancel |
| `<app>__<tool>` | `app_api` | Declared module API operations, including frame APIs |
| `ui__windows`, `ui__call` | `app_ui` | List open application frames and invoke live UI inspection/interaction actions |
| `apps__install` | `install` | Installation of built packages; together with `development`, managed environment preparation (`stacks__prepare`), custom provider registration (`stacks__register/update/import`), and native builds/dependencies that run project scripts |
| `main_agent__call` | `main_agent` | Interact with built-in agent sessions (`list`, `get`, `send`, `request`, `text`, `stop`, `catalog`, `models`) |
| `host__call` (`settings.*`, `modules.start/stop/autostart/console`), `stacks__preferences` | `host_control` | Native settings, environment defaults, and module lifecycle controls |
| `host__call` (`update.status`, `update.start`, `update.cancel`, `shutdown`), `stacks__remove` | `maintenance` | Signed host updates, unused environment removal, and application shutdown |

---

## 6. AI Agent, Providers, Conversations & Instances

### Inference Providers, Built-In Engine & Provider Proxy

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/agent/providers` | List configured API providers (keys and secret headers sanitized), local servers and installed agents. Answers at once; with `"scanning": true` servers and agents are still being looked for, ask again. `?rescan=1` looks for agents installed since, `?refresh=1` probes everything anew and waits |
| `PUT` | `/api/v1/agent/providers` | Create or update an API provider configuration |
| `PUT` | `/api/v1/agent/provider-order` | Reorder providers in the selector |
| `PUT` | `/api/v1/agent/provider-visibility` | Show or hide a built-in, local or CLI provider in the selector |
| `DELETE` | `/api/v1/agent/providers/{id}` | Remove a configured API provider |
| `GET` | `/api/v1/agent/providers/{id}/models` | Fetch available models from a saved provider |
| `POST` | `/api/v1/agent/models` | Probe models using unsaved provider settings |
| `GET` / `PUT` | `/api/v1/agent/current-route` | Read or set default provider/model route |
| `PUT` | `/api/v1/agent/identity` | Update local `.qbox` publisher display name |
| `GET` | `/api/v1/agent/catalog` | Unified discovery of API providers, local servers (Ollama/LM Studio), built-in engine, and detected CLI agents |
| `GET` | `/api/v1/agent/catalog/{provider}/models` | List models and capabilities for a specific catalog provider (`api:*`, `local:*`, `builtin:*`, `cli:*`) |
| `GET` | `/api/v1/agent/builtin` | Status of built-in WaveCut / Bonsai WebGPU engine and model cache |
| `POST` | `/api/v1/agent/builtin/engine` | Start the built-in WaveCut engine |
| `POST` | `/api/v1/agent/builtin/download` | Download the built-in model weights |
| `POST` | `/api/v1/agent/builtin/load` | Load the built-in model into WebGPU memory |
| `POST` | `/api/v1/agent/builtin/unload` | Unload the built-in model |
| `DELETE` | `/api/v1/agent/builtin/cache` | Delete downloaded built-in model files |
| `ANY` | `/api/v1/providers/{id}` & `/api/v1/providers/{id}/{path...}` | Authenticated reverse proxy to a configured provider (injects sealed credentials server-side; requires `providers` permission for apps) |

### Conversations (`/api/v1/agent/sessions`) & Module Agent Instances (`/api/v1/agent/instances`)

Both shell conversations (`/sessions/{id}`) and module-owned agent instances (`/instances/{id}`) share the same rich workspace contract:

| Method | Path | Description |
| --- | --- | --- |
| `GET` / `POST` / `DELETE` | `/api/v1/agent/sessions` | List, create, or delete all idle shell conversations |
| `GET` / `POST` | `/api/v1/agent/instances` | List or idempotently ensure (`ensure`) a module-owned agent instance |
| `GET` | `/api/v1/agent/instances/history` | List historical module-owned agent instances |
| `GET` / `DELETE` | `/api/v1/agent/{sessions\|instances}/{id}` | Read conversation/instance state and messages, or delete it |
| `POST` | `/api/v1/agent/{sessions\|instances}/{id}/messages` | Send a user turn (accepts idempotent `request_id`) |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/requests/{request}` | Poll status/result of a submitted `request_id` |
| `POST` | `/api/v1/agent/{sessions\|instances}/{id}/turns/{turn}/stop` | Cancel an active turn |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/turns/{turn}/text` | Read paginated text of a turn (`?field=output&offset=&limit=`) |
| `GET` / `PUT` | `/api/v1/agent/{sessions\|instances}/{id}/route` | Get or change the session's provider/model/effort route |
| `GET` / `PUT` | `/api/v1/agent/{sessions\|instances}/{id}/quota-settings` | Configure CLI usage-limit auto-retry settings |
| `GET` / `POST` | `/api/v1/agent/{sessions\|instances}/{id}/queue` | List or enqueue a follow-up message (up to 32) |
| `DELETE` | `/api/v1/agent/{sessions\|instances}/{id}/queue/{request}` | Cancel a queued message |
| `POST` | `/api/v1/agent/{sessions\|instances}/{id}/queue/{request}/steer` | Inject a queued message directly into the running turn |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/questions` | List pending structured questions from the agent |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/questions/{question}` | Inspect a single agent question |
| `POST` | `/api/v1/agent/{sessions\|instances}/{id}/questions/{question}/answer` | Submit answers to an agent question |
| `GET` / `PUT` | `/api/v1/agent/instances/{id}/tools` | Read or replace the agent's [tool permissions](agent-instance-api.md#tool-permissions-and-approvals) |
| `GET` / `POST` | `/api/v1/agent/instances/{id}/approvals[/{approval}]` | List the calls that wait for consent, or decide one |
| `GET` | `/api/v1/agent/instances/approvals` | One waiting read of these calls for all agents of the module |
| `GET` | `/api/v1/agent/instances/capabilities` | Every tool an agent can be permitted to use |
| `GET` / `POST` | `/api/v1/agent/{sessions\|instances}/{id}/files` | List or upload attachments (`multipart/form-data`, ≤ 16 MB/file) |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/files/{file}/read` | Read paginated text preview of an attachment |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/files/{file}/content` | Download raw attachment bytes |
| `GET` / `POST` | `/api/v1/agent/{sessions\|instances}/{id}/schedules` | List or create schedules bound to this conversation |
| `PUT` / `DELETE` | `/api/v1/agent/{sessions\|instances}/{id}/schedules/{schedule}` | Update or remove a conversation schedule |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/calls` | List archived LLM/tool call records |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/calls/{call}` | Inspect a single call record (`.../text` and `.../search` for paginated slices) |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/history/search` | Full-text search within conversation history |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/history/read` | Read a paginated history slice |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/jobs` | List delegated subtask worker jobs (`.../jobs/{job}` for details) |
| `POST` | `/api/v1/agent/sessions/{id}/jobs/{job}/stop` | Stop one subtask and what it started, also after the answer that started it |
| `GET` | `/api/v1/agent/{sessions\|instances}/{id}/context` | Inspect exact assembled model context log |
| `GET` / `PUT` | `/api/v1/agent/memory` | Read or toggle the Smart Memory and Self-improvement settings (retired `autosearch` is always `false`; writing it returns a `notice` and changes nothing) |
| `PUT` | `/api/v1/agent/{sessions\|instances}/{id}/memory/route` | Override the model route used for Smart Memory workers |
| `POST` | `/api/v1/agent/{sessions\|instances}/{id}/memory/record` | Submit explicit content to Smart Memory (`.../memory/operations/{op}` to inspect/cancel) |
| `GET` / `PUT` | `/api/v1/agent/result-review` | Read or toggle post-build Results Review |
| `GET` / `PUT` | `/api/v1/agent/flow/config` & `/api/v1/agent/flow/draft` | Read/save Flow Editor profile configuration and drafts (UI served at `/flow-editor/`) |
| `GET` / `POST` | `/api/v1/agent/native/sessions`, `/native/assignments`, `/sessions/import`, `/instances/native-sessions`, `/instances/import` | Discover, assign, and attach native CLI agent sessions |

---

## 7. Development Stacks & Project Plans

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/development/stacks` | List all 10 stack definitions, detected/managed environments, and Docker status |
| `POST` | `/api/v1/development/stacks/probe` | Probe host for installed SDKs and Docker daemon |
| `POST` | `/api/v1/development/stacks/attach` | Register an existing local SDK installation |
| `POST` | `/api/v1/development/stacks/prepare` | Acquire and verify a managed isolated SDK into Multidex's environment store |
| `DELETE` | `/api/v1/development/stacks/environments/{id}` | Remove a managed or attached environment record |
| `PUT` | `/api/v1/development/stacks/preferences` | Set default stack/environment preferences |
| `POST` | `/api/v1/development/stacks/providers` | Register a custom stack provider definition |
| `PUT` | `/api/v1/development/stacks/providers/{provider}` | Update a custom stack provider |
| `POST` | `/api/v1/development/stacks/providers/import` | Import a signed stack provider `.qbox` package |
| `GET` | `/api/v1/development/stacks/providers/{provider}/versions/{version}/resources/{kind}` | Fetch a provider's declared templates or resources |
| `GET` | `/api/v1/development/stacks/operations` | Query active/recent environment operations (`.../operations/{id}` and `POST .../operations/{id}/cancel`) |
| `POST` | `/api/v1/development/projects/plan` | Create an application build plan (stack recommendation & target matrix) |
| `GET` | `/api/v1/development/projects/plans/{id}` | Read current build plan state |
| `PUT` | `/api/v1/development/projects/plans/{id}` | Confirm or update build choices (stack, targets, source inclusion) |

---

## 8. Remote Store & P2P Sharing

### Remote Store & Local Sharing Controls

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/sharing` | Read sharing state, local catalog URL, archive path, and shared apps |
| `PUT` | `/api/v1/sharing/settings` | Enable/disable app sharing and configure store URL |
| `PUT` | `/api/v1/sharing/apps/{name}` | Toggle sharing for a specific installed app |
| `GET` | `/api/v1/sharing/export/{name}` | Export the active installed `.qbox` for `{name}` |
| `POST` | `/api/v1/sharing/remote-catalog` | Fetch and verify a signed catalog from a Remote Store or peer Multidex URL |
| `POST` | `/api/v1/sharing/install-remote` | Download, verify, and install a release from a Remote Store or peer catalog |
| `POST` | `/api/v1/sharing/pull-source` | Pull source-bearing release for *"Add OS support"* build workflow |
| `GET` / `DELETE` | `/api/v1/sharing/sources` & `/sources/{fingerprint}` | List or revoke allowed software sources |
| `GET` | `/api/v1/store`, `/store/products`, `/store/{product}/releases`, `/store/{product}/download/{version}/{filename}` | Store-compatible signed catalog and download routes served when sharing is enabled |

### Peer-to-Peer Protocol Endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/p2p/sharing/identity` | Instance node identity and public fingerprint |
| `GET` | `/api/v1/p2p/sharing/catalog` | Signed catalog of shared installed packages |
| `GET` / `POST` | `/api/v1/p2p/sharing/snapshot`, `/blob/{sha256}`, `/pull`, `/install` | Content-addressed `.qbox` snapshot and blob transfer between peers |
| `GET` | `/api/v1/p2p/peers` | List paired peers (`POST /pair`, `POST /confirm`, `DELETE /peers/{fingerprint}`) |
| `GET` / `POST` / `DELETE` | `/api/v1/p2p/authors` & `/authors/{fingerprint}` | List, trust, or remove trusted package authors |
| `GET` / `PUT` | `/api/v1/p2p/exports/{fingerprint}` | Manage capability bus exports per peer |
| `POST` | `/api/v1/p2p/bus/registry` & `/api/v1/p2p/bus/call` | Peer-authenticated cross-instance bus discovery and invocation |

## 9. Security, Secrets & Optional Profile

### Sealed Secrets & Transfer

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/security/secrets` | Inspect key-store backend status, locked/unavailable secret inventory, and restore-window trigger |
| `POST` | `/api/v1/security/secrets/retry` | Retry unlocking the OS key store and opening sealed secrets |
| `POST` | `/api/v1/security/secrets/forget` | Move unreadable/foreign sealed secrets aside after confirmation |
| `POST` | `/api/v1/security/secrets/restore-window` | Dismiss or record interaction with the *"What to restore"* prompt |
| `POST` | `/api/v1/security/settings/reset` | Reset corrupted/unreadable settings file to defaults |
| `POST` | `/api/v1/security/transfer/export` | Export password-encrypted `.mdxsecrets` file (provider keys + local publisher key) |
| `POST` | `/api/v1/security/transfer/import` | Decrypt and re-seal an `.mdxsecrets` transfer file under this machine's data key |

### Optional Quardexus Account Profile

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/profile` | Current sign-in status, account summary, and IAM reachability |
| `POST` | `/api/v1/profile/login`, `/register`, `/verify-email`, `/resend-verification`, `/forgot-password`, `/logout` | Standard email/username authentication lifecycle |
| `POST` / `GET` | `/api/v1/profile/oauth/{start,callback,status,complete,cancel,link}` | System-browser OAuth sign-in and account linking flow |
| `POST` | `/api/v1/profile/email`, `/email/confirm-current`, `/email/confirm`, `/password/code`, `/password` | Email and password update flows with verification codes |
| `GET` / `POST` | `/api/v1/profile/publisher` | Inspect or link publisher key attestation |
| `GET` / `POST` | `/api/v1/profile/appearance`, `/appearance/cached`, `/appearance/package`, `/notifications`, `/notifications/read` | Profile appearance presentation cache and notifications |

---

## 10. SSE Event Streams

- **`GET /api/v1/events`** — Main shell real-time Server-Sent Events stream. Publishes live updates for module status transitions (`started`, `stopped`, `installed`, `removed`), update availability/progress, conversation state changes (`agent_session_changed`), permission/approval queue changes, development stack operation progress, and UI debug actions.
- **`GET /api/v1/bus/stream`** — Application-scoped SSE stream delivering subscribed app events (`*`, `<app>.*`, `<app>.<event>`) and live UI-frame tool invocations to `window.mdx`.

---

## 11. Debug API (Opt-In)

Disabled by default. Enable under **Settings → Debug port** only during diagnostics:

> **Warning**: The Debug port serves an **unauthenticated** diagnostic HTTP API with full control over logs, settings, modules, UI actions, profiling, and shutdown. Keep **Only localhost** enabled and turn Debug port off when finished. Note that UI snapshot/query actions may open or activate application frames and are not strictly passive.

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/debug/version`, `/health`, `/status`, `/logs`, `/profile`, `/downloads`, `/events` | Host version, health, logs, Go pprof profile, download receipts, and SSE debug events (`/trace` returns HTTP 503) |
| `GET` / `PUT` | `/api/v1/debug/settings` | Read or modify host settings |
| `GET` / `DELETE` | `/api/v1/debug/modules` & `/modules/{name}` | Inspect or remove modules |
| `GET` / `POST` | `/api/v1/debug/bus/registry` & `/bus/call` | Inspect capability registry and invoke module tools directly |
| `GET` / `POST` / `DELETE` | `/api/v1/debug/ui/windows`, `/ui/actions`, `/ui/actions/{id}` | List live windows/frames and queue/read/cancel UI inspection & automation actions |
| `GET` / `POST` | `/api/v1/debug/update`, `/update/status`, `/shutdown` | Trigger/observe self-update or gracefully stop the host |
| `ANY` | `/api/v1/debug/agent/...` | Direct access to agent sessions, providers, and built-in engine controls |

---

## 12. Application UI SDK (`window.mdx`)

Multidex automatically injects [`multidex-app.js`](../internal/web/webapp/js/sdk/multidex-app.js) before application scripts in every hosted HTML frame, exposing a frozen **`window.mdx`** (`version: "1"`) object:

```js
// Context (theme & 20-language locale)
mdx.app;                                        // Installed module name
mdx.theme;                                      // "quardex" | "dark" | "light"
mdx.lang;                                       // Active locale code (e.g. "en", "ru")
const unsubCtx = mdx.onContextChange(({ theme, lang }) => { /* update UI */ });
const langs = await mdx.languages();            // Full catalog + current_locale

// Capability Bus (tools & events)
const unregister = mdx.registerTool('get_selection', async (args) => ({ text: '...' }));
const result = await mdx.call('other-app', 'do_work', { id: 42 }, { timeout_ms: 15000 });
await mdx.emit('item_saved', { id: 42 });
const off = mdx.on('other-app.*', (evt) => console.log(evt.from, evt.event, evt.payload));
const reg = await mdx.registry();

// Cross-App Drag & Drop (between visible split panes)
const stopDrag = mdx.dragDrop.draggable(el, { type: 'application/x-note', getData: () => ({ id: 1 }) });
const stopDrop = mdx.dragDrop.dropTarget(zone, { types: ['application/x-note'], onDrop: (d) => { /* ... */ } });

// Platform AI Providers & Module-Owned Agent Instances
const providers = await mdx.providers();
const reply = await mdx.runAgent({ provider: '...', instruction: '...', input: '...' });
const inst = await mdx.agents.ensure({ key: 'assistant' });
await mdx.agents.send(inst.id, { request_id: crypto.randomUUID(), text: 'Summarize today', provider: 'configured-provider-id' });
const stopWatch = mdx.agents.watch(inst.id, (state) => { /* live updates */ });

// App-Scoped Cron Timers
await mdx.cron.put({ id: 'hourly-sync', schedule: '0 * * * *', to: 'weather', tool: 'sync', args: {} });
const timers = await mdx.cron.list();
await mdx.cron.remove('hourly-sync');
```

See [APP_API.md](APP_API.md) and [agent-instance-api.md](agent-instance-api.md) for complete parameter schemas, permission declarations, and error codes.
