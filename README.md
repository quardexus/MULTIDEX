# Multidex

[![Go](https://img.shields.io/badge/Go-1.25+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License: BSD 3-Clause](https://img.shields.io/badge/License-BSD--3--Clause-blue.svg)](LICENSE)

[**Multidex**](https://multidex.cloud/) is a **local application catalog** and **GUI MCP adapter**: a unified Go + native WebView desktop shell that installs, isolates, runs, and shares signed `.qbox` applications while exposing their APIs and live graphical interfaces over MCP to multi-provider AI agents.

```text
┌──────────────────────────────────────────────────────────────────────┐
│  Multidex (Single Native Binary: GUI · TUI · Server · Daemon)        │
│                                                                      │
│  ┌─────────────────────┐  ┌──────────────────────┐  ┌─────────────┐  │
│  │ Desktop Shell UI    │  │ GUI MCP Adapter &    │  │ AI Agent    │  │
│  │ • App Catalog & Tabs│  │ Application Bus      │  │ Panel       │  │
│  │ • Split Panes       │◄─┤ • Tools / Skills     ├─►│ • Direct LLM│  │
│  │ • 20 Languages      │  │ • Live Frame UI Ctrl │  │ • CLI Agents│  │
│  └──────────┬──────────┘  │ • 8 Granular Rights  │  │ • WaveCut   │  │
│             │             └──────────┬───────────┘  └─────────────┘  │
│  ┌──────────▼────────────────────────▼────────────────────────────┐  │
│  │  Embedded Dexus Runtime (Reverse Proxy · Process & Docker Mgr) │  │
│  └──────────┬────────────────────────┬───────────────────┬────────┘  │
│             ▼                        ▼                   ▼           │
│     Native Binaries          Static / Full-Stack      Offline Docker │
│   (Go/Rust/C++/Python…)      Web Applications         Containers     │
└──────────────────────────────────────────────────────────────────────┘
```

## Highlights

- **Local Application Catalog**: manage full local applications (web, native binaries, interpreted runtimes, or offline Docker containers) packaged as Ed25519-signed `.qbox` archives with immutable version history, custom groups, per-app launch profiles, and durable data isolation.
- **GUI MCP Adapter**: turn installed local applications and their open UI frames into structured capabilities for external MCP clients (revisions `2025-03-26` through `2026-07-28`) and the built-in AI panel — governed by 8 operator-controlled permission groups and explicit action approvals.
- **Multi-Provider AI Agent & In-App Builder**: connect cloud and local LLMs (OpenAI, Anthropic, Gemini, Ollama, LM Studio, OpenRouter, Groq, Mistral, DeepSeek, xAI, Together, Perplexity, built-in WebGPU Bonsai/WaveCut) or native coding-agent CLIs via [AgentKit](https://github.com/quardexus/agentkit) (Claude Code, Codex, Antigravity, Cursor); create, edit, version (Git), and package new apps across 9 managed stacks (plus Docker container targets) without polluting global `PATH`.
- **One Self-Contained Native Binary**: runs as a desktop WebView GUI, terminal pseudographic console (`--console` / `--tui`), foreground HTTP server (`--server`), or detached daemon (`--daemon` / `-d`) with an in-process [Dexus](https://github.com/quardexus/dexus) engine.
- **Local-First Security & P2P Sharing**: loopback-only by default, OS key-store sealed secrets (Windows Credential Manager, macOS Keychain, Linux Secret Service), encrypted secret transfer files, mandatory Ed25519 package signatures, and peer-to-peer `.qbox` catalog sharing.

> See **[Features & UI Guide](docs/FEATURES.md)** for a full walkthrough of every screen and capability, and **[HTTP, SSE & MCP API Reference](docs/API.md)** for the complete endpoint catalog.

## Quick Start

### Prerequisites

- **Go 1.25+**
- **Node.js 20+**
- Native WebView build prerequisites:
  - **Windows**: MinGW-w64 GCC and G++ for the CGO WebView. The [Windows build script](docs/building.md#windows) detects standard MSYS2 UCRT64 and MinGW64 installations on x64.
  - **macOS**: Xcode Command Line Tools (`xcode-select --install`)
  - **Linux**: `build-essential pkg-config libgtk-3-dev libwebkit2gtk-4.1-dev`

Go resolves the pinned [Dexus](https://github.com/quardexus/dexus) (`v0.4.2`) and [AgentKit](https://github.com/quardexus/agentkit) (`v0.1.21`) modules directly from [`go.mod`](go.mod) with no local workspace required.

### Run from Source

```bash
# Desktop GUI
go run ./cmd/app

# Interactive terminal TUI
go run ./cmd/app --console

# Foreground headless server, or detached daemon
go run ./cmd/app --server
go run ./cmd/app --daemon   # alias: -d
```

### Build a Native Binary

The default app version lives in [version.go](internal/config/version.go).
A release tag and its source archive build with the same version, including
with plain `go build` and `go run`. No Git metadata is required.

GitHub Actions checks formatting, runs `go vet` and compiles the desktop
app without the optional engine on Windows, Linux and macOS. The desktop
app includes a local package archive, a client for remote catalogs and
peer sharing. Hosting a standalone package registry is outside this build.

```bash
# Engine-free standalone desktop binary (recommended for building from source)
node scripts/build-app.js --no-builtin-engine

# Platform shortcuts (includes Bonsai engine if BONSAI_DIST is configured)
make build          # Windows -> bin/multidex-app.exe
make build-unix     # macOS / Linux -> bin/multidex-app
```

See [Building & Platform Notes](docs/building.md) for full platform details, optional Bonsai WebGPU engine embedding (`BONSAI_DIST`), and installed package layouts.

## Packaged Applications (`.qbox`)

Every installed application is an Ed25519-signed `.qbox` archive containing a `manifest.json`, `icon.svg`, and payload:

```json
{
  "format_version": "1.0",
  "name": "example-app",
  "version": "1.0.0",
  "display_name": "Example App",
  "type": "app",
  "frontend": true,
  "runtime": { "mode": "native" },
  "executable": { "windows": "bin/example-server.exe", "linux": "bin/example-server" }
}
```

| Execution Mode | Description |
| --- | --- |
| **Native binary** | Compiled executable launched by embedded Dexus on an allocated `127.0.0.1` port |
| **Script / runtime** | Managed interpreter command (Node, Python, PHP, JVM, .NET) using `${PORT}` |
| **Static web** | Static HTML/CSS/JS application served directly by Multidex with injected SDK |
| **Docker container** | Offline digest-verified container image with loopback ingress and durable named volume |

Applications expose their HTTP interface under `/v1/{name}/…` and can declare physical **Tools**, declarative **Skills**, **Events**, and required capabilities (`uses`) through the [Application API](docs/APP_API.md).

## GUI MCP Adapter

Enable the MCP listener under **Settings → MCP port** (`http://127.0.0.1:<port>/mcp`). It follows the **Only localhost** switch: with the switch off, computers of the local network reach MCP too. External MCP clients receive:

- **Application discovery & execution**: `apps__list`, `apps__describe`, and `<app>__<tool>` for every permitted installed application capability.
- **Live GUI inspection & interaction**: `ui__windows` and `ui__call` to observe and drive open application frames.
- **Managed app development**: `sources__*`, `stacks__*`, `projects__*`, `apps__stage`, `apps__build`, and `apps__install`.
- **Host & main-agent controls**: `main_agent__call` and `host__call`, individually gated by 8 operator-managed permission toggles (`read`, `development`, `app_api`, `app_ui`, `install`, `main_agent`, `host_control`, `maintenance`).

See [MCP Module Development](docs/mcp-module-development.md) and [API Reference](docs/API.md#5-mcp-server-api) for full details.

## Documentation

### Core Guides
- **[Features & UI Guide](docs/FEATURES.md)** — complete overview of the catalog UI, split panes, MCP adapter, AI agent, builder, security, and sharing
- **[HTTP, SSE & MCP API Reference](docs/API.md)** — complete host HTTP API, SSE events, MCP server endpoints, and auth boundaries
- **[Building & Platform Notes](docs/building.md)** — native builds on Windows, macOS, and Linux, self-update, and platform contracts
- **[Single-Binary GUI, Console & Server Modes](docs/single-binary-cli-gui.md)** — desktop lifecycle, close-to-tray, and Windows PE/manifest design

### Applications, Packaging & Environments
- **[Application API (`APP_API`)](docs/APP_API.md)** — exposing Tools, Skills, Events, UI SDK (`mdx`), permissions, and peer calls
- **[QBOX Packaging Guide](docs/dex-packaging.md)** — QBOX 1.0/2.0, HTTP server contract, package dependencies, and signing
- **[QBOX Format Specification](internal/qdex/QBOX_FORMAT.md)** and **[QBOX 2.0 JSON Schema](internal/qdex/qbox-2.0.schema.json)** — the canonical package format
- **[Module Metadata](docs/module-metadata.md)** — manifest fields, targets, and compatibility metadata
- **[Module Groups API](docs/MODULE_GROUPS_API.md)** — system and custom library groups
- **[Development Environment Operations](docs/DEVELOPMENT_ENVIRONMENTS.md)** — isolated SDK acquisition and Docker delivery

### AI Agent, MCP & Diagnostics
- **[Agent Architecture & Runtime Contracts](docs/agent-architecture.md)** — prompt assembly, tool loop, workers, CLI sessions, and Flow Editor
- **[Application Building & Upgrades](docs/agent-building.md)** — creating and upgrading apps with the agent across supported stacks
- **[Agent Instance API](docs/agent-instance-api.md)** — module-owned agent instances, native resume, and history
- **[Smart Memory](docs/smart-memory.md)** — optional agent-directed working history, cross-conversation note tree and worker isolation
- **[MCP Module Development](docs/mcp-module-development.md)** — MCP protocol revisions, 8 rights, and development workflow
- **[Source History](docs/source-history.md)** — internal Git versioning for generated application sources
- **[Shell UI Debug Queries](docs/debug-ui.md)** · **[Debug Bus](docs/debug-bus.md)** · **[Download Receipts](docs/debug-downloads.md)**
- **[History Deletion](docs/agent-history-deletion.md)** · **[Native Dropdowns](docs/native-controls.md)**

## Repository Layout

```text
.
├── cmd/
│   ├── app/              # Unified GUI / TUI / server / daemon entry point
│   ├── server/           # Legacy headless compatibility entry point
│   └── enginetest/       # Built-in WebGPU engine diagnostic CLI
├── docs/                 # Feature, API, architecture, packaging, and build guides
├── flow-editor/          # Embedded visual agent Flow Editor UI
├── internal/
│   ├── agent/            # Conversations, tool loop, workers, memory, flows, instructions
│   ├── api/              # HTTP/SSE API, MCP server, sharing, profile, embedded Dexus glue
│   ├── appbuild/         # Immutable candidate staging and multi-stack build pipelines
│   ├── appbus/           # Capability registry, permissions, grants, approvals, receipts
│   ├── appcontract/      # Package manifest and capability contract validators
│   ├── config/           # Persistent settings configuration and migrations
│   ├── qboxstore/         # Local package archive, release channels and peer sharing
│   ├── inference/        # Direct LLM, CLI agent, and built-in Bonsai/WaveCut adapters
│   ├── installer/        # Signed .qbox extraction, verification, and activation
│   ├── qdex/             # QBOX 1.0 / 2.0 format, JSON Schema, archive validation
│   ├── qsign/            # Ed25519 package, catalog, and request signatures
│   ├── securematerial/   # OS key-store secret sealing and encrypted transfer format
│   ├── selfupdate/       # Signed atomic self-update (portable, macOS DMG, Linux DEB)
│   ├── sourcegit/        # Internal Git object store for generated app source history
│   ├── stackmanager/     # Isolated SDK discovery, acquisition, and Docker delivery plans
│   ├── web/              # Embedded desktop/mobile SPA (20 locales, OFL fonts)
│   └── webview/          # Native WebView2 / Cocoa / WebKitGTK bindings & system tray
└── scripts/              # Build, resource stamping, web-asset packing, fonts, and signing tools
```

## License

[BSD 3-Clause](LICENSE) © Quardexus. Bundled web fonts are distributed under the SIL Open Font License 1.1 (see [`internal/web/webapp/assets/fonts/NOTICE.txt`](internal/web/webapp/assets/fonts/NOTICE.txt)); native WebView bindings include MIT and Microsoft BSD-3-Clause notices under [`internal/webview/`](internal/webview/UPSTREAM.md); built-in WebGPU runtime patches carry MIT attribution in [`scripts/bonsai-prefix-native/LICENSE`](scripts/bonsai-prefix-native/LICENSE).

See [Contributing](CONTRIBUTING.md) for the contributor license agreement.
