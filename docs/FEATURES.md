# Multidex Features & UI Guide

**Multidex** is a **local application catalog** and **GUI MCP adapter** delivered as a single self-contained Go + native WebView desktop binary. It installs, isolates, runs, versions, and shares signed `.qbox` applications locally, while exposing their capabilities and live UI frames over MCP and to a built-in multi-provider AI agent.

---

## Table of Contents

1. [Shell, Workspace & Split Panes](#1-shell-workspace--split-panes)
2. [Local Application Catalog & Library](#2-local-application-catalog--library)
3. [Embedded Dexus Engine & Version Management](#3-embedded-dexus-engine--version-management)
4. [GUI MCP Adapter (External Agents)](#4-gui-mcp-adapter-external-agents)
5. [Built-in AI Agent, Providers & Automation](#5-built-in-ai-agent-providers--automation)
6. [In-App Application Builder & Development Environments](#6-in-app-application-builder--development-environments)
7. [App-to-App Permissions & Action Approvals](#7-app-to-app-permissions--action-approvals)
8. [Remote Store & Peer-to-Peer Sharing](#8-remote-store--peer-to-peer-sharing)
9. [Security, Sealed Secrets & Publisher Identity](#9-security-sealed-secrets--publisher-identity)
10. [Optional Quardexus Profile, Network Access & Updates](#10-optional-quardexus-profile-network-access--updates)
11. [Run Modes, Launch Flags & Current Boundaries](#11-run-modes-launch-flags--current-boundaries)

---

## 1. Shell, Workspace & Split Panes

Multidex renders all management views and installed web applications inside one native desktop window (with full browser access on the configured HTTP port).

### Navigation & Shell Views

- **Sidebar**: **Dashboard**, **Library**, **Dexus Engine**, and **Settings**, plus **Toggle menu** to collapse the sidebar, the **Profile** button at the top, the running version button (`v<version>`) at the bottom (opens release notes), and the **AI** button to toggle the agent panel. From December 24 to January 14 it snows behind the sidebar.
- **Dashboard**: live summary of embedded Dexus Engine status, active HTTP port, running/total module counts, and quick-launch cards for running applications with UIs.
- **Application Tabs**: one tab per open application. Clicking **Back** returns to the Library while keeping tabs open; closing a tab leaves its backend process running, and stopping a module automatically closes its tab. An active application can contribute up to 8 custom navigation items to the sidebar.
- **Single-Window Ownership**: opening an application in a second browser window transfers the active frame there and displays *"Opened in another window"* in the first window, unless **Allow multiple windows** is enabled in the application's config.

### Desktop Split Panes & Cross-App Drag-and-Drop

On desktop viewports, open application tabs can be tiled side-by-side or stacked:

- **Drag docking**: drag any app tab over the workspace area and drop onto the **Left**, **Top**, **Right**, or **Bottom** zone of a visible pane (`Esc` cancels). A split direction is disabled when the target is under 320 px wide for a vertical divider or 240 px high for a horizontal divider.
- **Keyboard docking**: with a tab focused, press `Alt+Shift+Arrow` to dock to that side of the focused pane, and `Alt+Shift+Enter` to undock.
- **Split groups**: dropping a tab onto the tab bar opens it full-screen while keeping the remaining split intact and set aside; clicking any tab in a set-aside split restores the entire layout. An app outside a group opens in its own full tab. Select any tab of the previous group to return to the same split and sizes.
- **Resize panes** — drag the shared edge, or focus it and use the arrow keys. Press `Esc` during a drag to cancel. Double-click the divider or press `Enter` to return to equal sizes. Layouts last until the page reloads.
- **Own window** (Windows desktop): dragging a tab out of the main window gives the application a window of its own.
- **Cross-app drag-and-drop**: applications using the `mdx.dragDrop` SDK can drag typed JSON payloads (up to 64 KiB) directly between visible split panes.

### Themes, Localization, System Tray & Responsive Phone Layout

- **20 Interface Languages**: switchable live under **Settings → Language** with no restart required.
- **Themes**: **Default** (protocol id `quardex`), **Dark**, and **Light**; theme and language changes propagate live to open application frames via `mdx.onContextChange`.
- **Close to Tray**: enabled by default (**Settings → Close to tray**). Closing the desktop window keeps Multidex, running apps, and scheduled tasks active in the system tray (Open / Exit). Relaunching the executable restores the existing window.
- **Phone / Narrow Layout** (`≤ 767 px` width or small touch viewports): switches to a top header with Menu and AI toggles, slide-out navigation drawer, full-screen app view, and full-screen AI chat. Desktop split panes return automatically when resized wider.

---

## 2. Local Application Catalog & Library

**Library** is the primary catalog of installed local applications. Unlike lightweight browser widgets, Multidex applications can be full native executables, managed language runtimes, static web apps, or offline Docker containers.

- **Organization**: modules are grouped into system views (**Apps**, **Skills**, **Tools**) or user-defined **Custom Groups** (see [Module Groups API](MODULE_GROUPS_API.md)). Type labels change presentation only — any module may expose backend APIs, UI frames, tools, skills, and events.
- **Installing `.qbox` Packages**: click **Library → Install .qbox** (also supports legacy `.qdex`) to install one or multiple signed packages sequentially:
  - A valid **Ed25519 publisher signature** is mandatory.
  - Unknown publishers prompt *"Trust package author?"* showing the publisher identity and fingerprint before proceeding (a signature proves publisher identity, not software safety).
  - Multi-target packages prompt *"Choose how to run this application"* (e.g., native binary vs. Docker container).
  - Development stack provider packages route automatically to **Settings → Development environments** rather than the Library.
- **Package Dependencies**: if a package declares `dependencies`, Multidex checks availability on start and refuses to launch with *"Cannot start: required packages are unavailable."* rather than installing silently.
- **Per-Application Configuration** (card **Config** gear):
  - **Command**, **Working Directory**, **Launch arguments**, and **Environment** variables.
  - **Secret environment**: write-only secret variables stored outside `dexus.yml` and sealed with the machine data key.
  - **Autostart**, **Frontend** toggle, **Group**, **Allow multiple windows**, and **Application execution** target switching (reinstalls the selected target from the same signed package).
  - Launch configuration changes take effect on the next module restart.
- **Uninstalling**: stops the module and removes installed program files. Persistent application data lives outside the install directory and is kept by default unless *"Also delete this module's data"* is checked, which also deletes the conversations and the memory of the module's own agents. Kept data waits for the same publisher: a module of another publisher with the same name starts empty (archived `.qbox` versions and Docker named volumes are never deleted by uninstall).

---

## 3. Embedded Dexus Engine & Version Management

Multidex embeds the [Dexus](https://github.com/quardexus/dexus) runtime in-process — no external orchestrator daemon is required.

- **Dexus Engine View**: displays a live table of every installed module (`Module`, `Run`, `Version`, `Port`, `PID`, `Auto`) with one **Start**/**Stop** button per module, **API** (declared tools/skills/events), **Permissions** (with pending request badge), **Logs**, **Versions**, and a download button that saves the active version as `.qbox`. The table shows 15 modules per page.
- **Immutable Version Archive (**Versions**)**:
  - Lists every locally archived version with channel and size.
  - **Use this version**: verifies and activates an older or newer archived `.qbox`, preserving user configuration and restarting the module if running.
  - **Edit from this**: opens an AI agent chat initialized against the exact source revision of that archived version.
  - **Export**: downloads the signed `.qbox` archive.
  - **Delete / Delete old versions**: deletes inactive versions manually or previews bulk pruning (always preserving the active version and the newest version of each channel; Multidex never prunes versions automatically).

---

## 4. GUI MCP Adapter (External Agents)

Multidex turns installed local applications and their live graphical interfaces into an **MCP server** for external AI clients (Claude Code, Codex, Cursor, custom MCP hosts, etc.).

- **Activation**: configure **Settings → MCP port** (empty disables the listener). The server listens at `http://127.0.0.1:<port>/mcp`, and on the local network when **Only localhost** is off (also accepts `/` and `/api/v1/mcp` on the dedicated MCP port; the main host port does not serve MCP).
- **Development storage** accepts up to 4,096 workspace records and 16,384 journal records between cleanup passes. Existing credentials and recorded request IDs remain usable at the limit. An unsuccessful address change keeps sessions when the original listener can be restored.
- **Protocol Support**: serves both MCP session generations — protocol revisions `2025-03-26`, `2025-06-18`, `2025-11-25` and the `2026-07-28` revision — over Streamable HTTP (JSON-RPC `POST`, SSE `GET`, session termination `DELETE`).
- **8 Granular Operator Permissions** (all enabled by default, toggled individually under **Settings → MCP connection and permissions**):
  1. `read` — **Documentation and metadata** (documentation, discovery, source reads, environment catalogue, and owned plan/operation status)
  2. `development` — **Module source and builds** (package sources, drafts, builds, project configuration, environment probe/attach/cancel)
  3. `app_api` — **Module APIs** (calling `<app>__<tool>` capabilities on installed modules, including frame APIs)
  4. `app_ui` — **Module interfaces** (`ui__windows`, `ui__call` — inspecting and operating live application frames)
  5. `install` — **Module installation** (`apps__install`; together with `development`, managed environment preparation, custom provider registration, and native builds/dependencies that run project scripts)
  6. `main_agent` — **Communicate with the main agent** (`main_agent__call`: `list`, `get`, `send`, `request`, `text`, `stop`, `catalog`, `models`)
  7. `host_control` — **Host settings and control** (`host__call`: `settings.get`, `settings.update`, `modules.start`, `modules.stop`, `modules.autostart`, `modules.console`; environment defaults)
  8. `maintenance` — **Maintenance and updates** (`host__call`: `update.status`, `update.start`, `update.cancel`, `shutdown`; unused environment removal)
- **MCP Resources & Prompts**:
  - Resources: `mdx://development/getting-started`, `mdx://development/instructions/<topic>`, `mdx://development/workspace-snapshot`, and deterministic zero-arg read-only module tools under `mdx://apps/<app>/<tool>`.
  - Prompts: `mdx-apps`, `mdx-development`, and `mdx-features`.
- **Approval Safety**: tools marked `confirm: true` still require explicit human approval in Multidex; no MCP client can approve its own request.

See [MCP Module Development](mcp-module-development.md) and [API Reference § MCP Server API](API.md#5-mcp-server-api) for exact schemas and examples.

---

## 5. Built-in AI Agent, Providers & Automation

The slide-out **AI Panel** provides a full multi-provider agent workspace wired directly into installed apps, live UI frames, and the app builder.

### Multi-Provider LLM & CLI Agent Routing

- **API Providers** (**Providers & settings → API providers**): built-in presets for **Anthropic**, **OpenAI**, **Google Gemini**, **OpenRouter**, **Groq**, **Mistral**, **DeepSeek**, **GLM**, **xAI Grok**, **Together AI**, **Perplexity**, local **Ollama**, **LM Studio**, **Jan**, **llama.cpp**, **vLLM**, and **Custom OpenAI-compatible** endpoints. Running local Ollama and LM Studio instances are detected automatically.
- **Per-Chat Selection**: choose provider, model, and reasoning **Effort** per conversation; keys and custom headers are sealed locally with the OS data key.
- **Built-in Local Engine (WaveCut / Bonsai)**: optional embedded WebGPU inference engine supporting **Start WaveCut Engine**, **Download**, **Load model**, **Unload model**, and **Delete downloaded model** (text-only).
- **Native CLI Agents** (via [AgentKit](https://github.com/quardexus/agentkit)): automatically detects installed **Claude Code** (`claude`), **Codex** (`codex`), **Antigravity** (`agy`), and **Cursor** (`cursor-agent`) under **Providers & settings → Environment**. Multidex keeps one native CLI session per chat, runs Multidex tools directly, and offers automatic retry with configurable interval (default 60 minutes) when a CLI hits usage limits.

### Chat, Queue, Forms & Flow Editor

- **Composer**: `Enter` sends, `Shift+Enter` inserts a newline. Attach files via paperclip, drag-and-drop, or paste (up to **8 files**, **32 MB** total per message, **16 MB** per file).
- **Message Queue & Steering**: messages submitted during an active turn queue (up to 32 items) and survive window closes or restarts. Supported routes allow **Send into the current turn** to steer an in-flight turn immediately.
- **Structured Agent Questions**: the agent can present interactive forms (up to 3 questions at a time, choice or free-text) and pauses until the user submits answers.
- **Conversation History**: reopen past chats, paginate archives (*"Load more"*), delete individual chats, or delete all idle history (never deleting running chats, queued chats, schedule-owning chats, Smart Memory notes, or external CLI sessions).
- **Agent Context Log & Flow Editor**: inspect the exact model context via **Providers & settings → Agent context log → Open**, or customize flow profiles locally at `/flow-editor/`. A separate development editor must set `MULTIDEX_FLOW_EDITOR_ORIGIN` on the host to its exact loopback origin, including scheme and port.

### Scheduler, Subtasks & Smart Memory

- **Schedules**: create one-time or recurring tasks (**Calendar** or **Cron**, explicit time zone, optional provider/model/effort/fallback) via chat or the composer **Scheduler** dialog (**This conversation**, **Other conversations and agents**, **Application timers**). Tasks run while Multidex is running (including in tray).
- **Subtasks**: the agent can delegate independent background work to isolated subagents displayed as cancellable **Subtask cards**.
- **Smart Memory** (optional, off by default): while it is on, the agent itself decides when to search, read, edit or remove records of the chat's working history (the visible chat keeps the original) and when to search or record facts in a shared note tree; nothing is looked up or recorded automatically. **Self-improvement** points out a tool fix found in the current turn so the agent can keep it, and lets it read earlier lessons. See [Smart Memory](smart-memory.md).
- **Context Optimization**: direct-LLM conversations automatically compact earlier history when approaching context limits, showing a context indicator chip.

---

## 6. In-App Application Builder & Development Environments

Users can ask the AI agent (or an external MCP client) to build new local applications or modify existing ones end-to-end.

- **Guided Build Pipeline**: `projects.plan` (presents an interactive **Stack Choice Card** showing ready/installable stacks, source inclusion toggle, and native/Docker targets) → `apps.stage` → `apps.dependencies` → `apps.build` (produces an Ed25519-signed `.qbox`) → `apps.install`.
- **10 Supported Application Stacks** (**Settings → Development environments**):
  - **Web** (static HTML/CSS/JS)
  - **Node.js** (JavaScript / TypeScript)
  - **Go**
  - **Python**
  - **PHP**
  - **C# / .NET**
  - **Java / Kotlin** (plain JVM, Maven, Gradle)
  - **Rust**
  - **C / C++** (CMake with an existing toolchain)
  - **Docker container targets** (detected automatically; Multidex never installs or starts the Docker daemon itself)
- **Isolated Environments**: managed toolchains are acquired into Multidex's isolated environment tree without modifying the host's global `PATH`. Existing local SDKs can also be attached explicitly (**Connect existing**), or custom stack providers imported via `.qbox` (**Import provider QBOX**).
- **Internal Git Source History**: generated application sources are versioned automatically in an internal Git store per app (see [Source History](source-history.md)).
- **Optional Results Review**: when enabled under **Providers & settings**, the agent validates a newly built or edited app against the user's request before finishing.

---

## 7. App-to-App Permissions & Action Approvals

Inter-application and agent tool calls flow through Multidex's capability bus (`internal/appbus`) governed by operator policy:

- **Three Policy Modes** (**Settings → App-to-app API policy**):
  - **Open**: allows calls except tools explicitly requiring a saved grant.
  - **Declared** (default): caller must be signed and declare the target capability in `manifest.json` (`uses`); mutating calls require user consent.
  - **Grants**: every cross-app call requires an explicit saved grant.
- **Permissions Dialog** (**Dexus Engine → Permissions**): inspect declared permissions, saved grants, pending requests (**Allow** / **Deny**), and pending action approvals. Opens automatically when an install requests new access or a call is blocked.
- **One-Time Action Approvals (`confirm: true`)**: sensitive tools pause and display caller, effect, and exact arguments. An approval is single-use, bound strictly to those exact arguments, expires after **10 minutes**, and is retried using the issued `plan_id`. No agent can approve its own request.
- **Platform Capabilities**: applications can invoke built-in virtual targets `providers` (configured AI providers), `cron` (app-scoped timers), and `mdx` (shell language/theme context).

---

## 8. Remote Store & Peer-to-Peer Sharing

- **Remote Store** (**Dexus Engine → Remote Store**): loads signed application catalogs from the configured store URL (default `https://multidex.quardexus.com`), displays OS/architecture compatibility, runtime mode, source availability, and declared API, and offers **Install**, **Update**, or **Add OS support** (pulls source-bearing releases into an agent build chat for the current OS).
- **Cryptographic Verification**: every remote install verifies the catalog signature, archive SHA-256 digest, and package publisher Ed25519 signature. Unknown sources prompt *"Unknown software source"* (**Install once** or **Add source to allowed and install**). App updates are strictly manual.
- **Peer-to-Peer App Sharing** (**Dexus Engine → Sharing**): disabled by default (**Allow app sharing**). When enabled, the module table gets a **Sharing** column with a checkbox per app, and the checked apps are offered as `.qbox` packages via a local catalog URL that another Multidex instance can load through **Remote Store → Load catalog** (requires **Only localhost** to be off for LAN access). Each instance has a unique node key for peer identification.

---

## 9. Security, Sealed Secrets & Publisher Identity

- **OS Key-Store Sealing**: Multidex seals sensitive material using a single per-OS-user data key stored in the platform key store:
  - **Windows**: Credential Manager (`Quardexus/Multidex/data-key-v1`)
  - **macOS**: Keychain
  - **Linux**: Secret Service (falls back to owner-only `multistor/security/data-key.json` when no key store is available)
- **What Is Sealed**: API provider keys and custom headers, write-only module secret environment variables, Quardexus ID session token, local publisher private key, instance node key, and saved MCP operations. Plain `multidex-config.v2.json` settings contain no secrets (sensitive fields live in `multidex-config.protected.json` in `multistor/security/`).
- **Non-Destructive Lock Handling**: if the OS key store is locked or the installation was copied from another machine, Multidex never overwrites unreadable secrets — normal UI continues working (a module starts without the variables that do not open, and its log says which) while **Settings → Security → What to restore…** guides recovery.
- **Encrypted Secret Transfer (`.mdxsecrets`)**: **Settings → Security → Transfer secrets…** exports provider keys, module secret variables and the local publisher key encrypted with a user password (minimum 10 characters). **Load secrets…** on the target machine re-seals them under the new OS user's data key without overwriting working keys. Session tokens and node keys are never exported.
- **Publisher Identity**: configured under **AI panel → Providers & settings → Publisher identity**. Signs every locally built `.qbox` package with an Ed25519 key pair.

---

## 10. Optional Quardexus Profile, Network Access & Updates

- **Optional Quardexus Account**: accessible from the top-left **Profile** button (default IAM: `https://iam.quardexus.com`). Supports email/password sign-in, sign-up with email verification, browser OAuth sign-in, email/password changes, and session management. Completely optional — apps, Remote Store, P2P sharing, built-in AI agent, and MCP all work without signing in.
- **Network Access & Admin Token**:
  - **Settings → Only localhost** is **on** by default (`127.0.0.1`). Turning it off without an admin token prompts an explicit confirmation warning because LAN clients receive full control.
  - Setting `MULTIDEX_ADMIN_TOKEN` before startup protects non-localhost and reverse-proxy/tunnel access with a Bearer token or browser unlock screen (`multidex_session` + `multidex_csrf` cookies). Tunneled/proxied clients are refused unless `MULTIDEX_ADMIN_TOKEN` is configured. Modules do not inherit the token.
- **Host Self-Update**: checks `https://update.quardexus.com` after launch and every 6 hours, displaying release notes with **Later** / **Update**. Uses signed atomic replacement (detached updater on Windows, atomic directory/file swap on macOS `.app`/DMG and Linux `.deb`/portable) with health-gated rollback on failure.
- **Diagnostics**: live module logs (**Dexus Engine → Logs**), host log (`multistor/runtime/logs/multidex-app.log`), Agent context log, and an opt-in **Settings → Debug port**. It listens on loopback by default. If LAN access is explicitly enabled, a configured administrator token is required for remote requests. An empty token leaves the API open. Keep diagnostics disabled when idle. Queries and snapshots may activate app frames.

---

## 11. Run Modes, Launch Flags & Current Boundaries

### Launch Modes & Flags

```bash
multidex-app                     # Native desktop WebView GUI (default)
multidex-app --console           # Interactive terminal TUI (alias: --tui)
multidex-app --server            # Foreground headless HTTP server
multidex-app --daemon            # Detached background daemon (alias: -d)
multidex-app --<alias>-<flag>    # Forward a launch flag to one installed app for this run
multidex-app --auth-url <url>    # Select an alternate IAM authentication endpoint
multidex-app --auth-test         # Use local IAM test mode (shows Dev Mode badge)
```

The terminal shows the same Library, agent, providers and settings, in English or Russian. **Actions** runs the functions a module declares: a form asks for the values, the answer appears as text, a table or JSON, and a dangerous function asks first. A module with its own terminal interface opens with `Enter`. `?` or `F1` lists the keys of the open screen.

Port selection is stored in `multistor/security/multidex-config.v2.json` (default `8000`; automatically advances to the next free port if busy). Legacy executable-adjacent `multidex.json` is ignored once saved settings exist.

### Known Current Boundaries

The following capabilities are intentionally not part of the current release:

- Manual "Check for updates" button, automatic app updates, or beta/nightly update channel switcher.
- Dedicated UI screens for P2P peer pairing / trusted source management (managed via HTTP API) or deleting individual Smart Memory notes.
- CLI `--port` launch flag (configured in `multistor/security/multidex-config.v2.json`).
