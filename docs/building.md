# Building Multidex

The desktop app (`cmd/app`) embeds a native WebView, which requires CGO on
Windows, macOS and Linux — so the unified GUI/TUI/server binary must be built **natively
on each OS**. Pure Dexus/TUI packages cross-compile with `CGO_ENABLED=0`, while
full desktop builds include the native WebView.

This page describes building the **Multidex host**. Its Go/Node prerequisites
are separate from the environments used to build installed applications.
Planned application builds support Web, JS/TS Node, Go, Python, PHP, .NET,
Java/JVM, Rust and C/C++ through registered provider profiles, plus exact
native or Docker delivery targets. Read
[application building](agent-building.md),
[QBOX packaging](dex-packaging.md) and
[environment operations](DEVELOPMENT_ENVIRONMENTS.md) for that flow; the host
build commands below do not install SDKs for application stacks.

## Version and build scope

Check out a release tag to reproduce its source version. For example,
`git checkout v0.8.17` sets the default version to `0.8.17`. Source ZIPs
and checkouts without tags use the same tracked value in
[`internal/config/version.go`](../internal/config/version.go).
A development commit can already carry the number of an upcoming release.
This number alone does not certify an official signed download.

For an explicitly versioned build, use
`node scripts/build-app.js --no-builtin-engine --version 0.8.17`.
An explicit version applies to that build only. The standard workflow checks
the engine-free desktop build on Windows, Linux and macOS. The host keeps
its local QBOX archive and can share published packages with peers. A separate
registry service is not part of the source distribution.

## Dependencies

Building from source requires **Go 1.25+** and **Node.js 20+**.
[`go.mod`](../go.mod) pins the exact versions of
[Dexus](https://github.com/quardexus/dexus) and
[AgentKit](https://github.com/quardexus/agentkit) without local filesystem
replacements. Standard module mode (`GOWORK=off`, the default when no parent
`go.work` is present) fetches all Go dependencies directly through the Go
module proxy.

The optional Bonsai built-in WebGPU engine is a separate build input. Point
`BONSAI_DIST` at a prepared engine payload to embed it, or omit it explicitly
for an engine-free build:

```bash
node scripts/build-app.js --no-builtin-engine
```

That command preserves the normal platform resource checks, embedded web asset
packing, and version/trust flags. Plain `go run ./cmd/app` works for local
development without embedding the engine payload.

## Windows

On Windows x64 install MinGW-w64 with both GCC and G++. For MSYS2, run
`pacman -S --needed mingw-w64-ucrt-x86_64-gcc` in the UCRT64 terminal once.
From PowerShell in the folder containing `go.mod`, run these commands.

```powershell
node scripts/build-app.js --no-builtin-engine
if ($LASTEXITCODE -eq 0) { .\bin\multidex-app.exe }
```

The desktop build enables CGO for the compiler process and uses the toolchain on
`PATH`. If the default compiler pair is missing, the x64 build checks
`C:\msys64\ucrt64\bin` and then `C:\msys64\mingw64\bin`. Custom compiler
settings in `CC` and `CXX` take precedence. The script leaves the system
environment and saved Go settings unchanged.

For a nonstandard installation or direct `go run ./cmd/app`, set up the
current PowerShell session first. Adjust the path to match your compiler.

```powershell
$env:Path = "C:\msys64\ucrt64\bin;$env:Path"
$env:CGO_ENABLED = "1"
Get-Command gcc, g++ -ErrorAction Stop
go env CGO_ENABLED CC CXX
```

If Go reports `undefined: WebView`, check that CGO is enabled. Go skips
`internal/webview/webview.go` when CGO is off. Building `./cmd/server`
separately is unnecessary for the desktop app.

Windows builds stamp the executable icon, version info, and
`consoleAllocationPolicy=detached` manifest using `goversioninfo` (automatically
invoked via `go run` when not on `PATH`).

## macOS

```bash
xcode-select --install   # clang + system WebKit/Cocoa
brew install go
make build-unix          # bin/multidex-app
cd bin && ./multidex-app
```

Notes:
- A locally built binary carries no quarantine attribute — it runs without
  signing or notarization. Downloaded binaries need a one-time
  `xattr -d com.apple.quarantine multidex-app && chmod +x multidex-app`.
- Binaries extracted from installed `.qbox` packages have quarantine metadata
  cleared by the app. A Darwin executable must be code-signed before packaging:
  `signature.json` covers those final executable bytes, and install never
  rewrites them after package verification.
- New installs bind to localhost only (`only_localhost: true`); enabling
  sharing on `0.0.0.0` triggers the standard macOS firewall prompt.

## Linux

```bash
sudo apt-get install -y golang build-essential pkg-config libgtk-3-dev libwebkit2gtk-4.1-dev
make build-unix
cd bin && ./multidex-app
```

The Linux WebView uses GTK3 and WebKitGTK 4.1 (libsoup 3). Install Go 1.25 or
newer if the distribution's `golang` package is older. Runtime execution on
Debian/Ubuntu requires the GTK3 and WebKitGTK 4.1 shared libraries:

```bash
sudo apt-get install -y libgtk-3-0 libwebkit2gtk-4.1-0
```

The single binary selects its frontend at launch:

```bash
cd bin
./multidex-app                 # desktop GUI
./multidex-app --console       # pseudographic TUI (alias: --tui)
./multidex-app --server        # foreground HTTP server
./multidex-app --daemon        # detached HTTP server (alias: -d)
```

## Installed package layouts and self-update

Installed Linux `.deb` packages keep their executable under
`/usr/lib/multidex/multidex-app`, with `/usr/bin/multidex` as the launcher
symlink. Package data is kept outside the executable and bundle directories:

- Linux: `${XDG_CONFIG_HOME:-$HOME/.config}/Multidex/multistor`
- macOS: `$HOME/Library/Application Support/Multidex/multistor`

The update API identifies installations with `update_package` (`app`, `deb`,
or an empty string for a portable executable):

- An installed macOS `.app` selects the separately signed DMG manifest, verifies
  the archive and bundle, exchanges application directories atomically, and
  requires health confirmation from the exact new process/version before
  releasing the rollback copy.
- An installed `.deb` selects the separately signed `.deb` manifest, verifies
  the package in the user's cache, installs via `pkexec /usr/bin/apt-get install`,
  and restarts the installed executable with the same arguments and HTTP port.
- Raw portable executables retain their adjacent data directory and self-update
  path.

## Built-in engine visibility

The built-in Bonsai engine runs in a hidden native window on Windows, macOS,
and Linux. Cocoa and GTK suppress presentation during creation; the dedicated
macOS engine process also stays out of the Dock. Set
`MULTIDEX_ENGINE_WINDOW=visible` for a diagnostic window, or use
`go run ./cmd/enginetest -hidden` to exercise the production visibility mode.
On macOS 14+ the hidden engine opts out of WebKit's inactive scheduling
suspension through its public API.

## Platform notes baked into the code

- Native module processes: on Windows they spawn without console windows;
  on Unix each module gets its own process group (`Setpgid`). Process-tree
  cleanup and the module mutation lease are distinct from container lifecycle.
  Docker CLI/plugin termination does not prove that a daemon-owned container
  stopped: container execution reconciles its durable ownership journal and
  preserves the module's named data volume.
- Self-update: Windows hands the verified staged image to a detached copy of
  the current executable, which waits for the exact old process and its update
  lock before replacing the live file. Linux/macOS keep the old process as the
  watchdog and atomically rename the same-directory staged image. Both paths
  preserve argv/CWD, require frontend-confirmed health from the exact new
  version/PID, terminate the exact unhealthy replacement tree, and only then
  roll back before relaunching. A vanished original CWD falls back to the
  installation directory rather than stranding the restart.
- `.qbox` install: QBOX2 selects an exact OS/CPU native or container target,
  checks signed artifacts and host/runtime prerequisites, then applies the
  structured launch. It does not infer a runtime from PATH or pull a registry
  image at installation. QBOX1 retains its per-OS `executable` map and legacy
  runtime behavior. On Unix the installer chmods native executables `0755`;
  on macOS it clears quarantine. It never signs or rewrites executable bytes
  covered by `signature.json`. Missing targets/prerequisites fail explicitly;
  a package need only include its intentionally declared supported targets.
- The legacy single-app migration is Windows-only by definition and is skipped
  elsewhere.

## Agent-built application sources

Multidex keeps one working copy per generated application and versions its
source internally with Git. Existing snapshots migrate automatically; package
archives and the agent's artifact references remain unchanged. See
[source history](source-history.md) for storage, migration, rollback, locking,
and maintenance boundaries.
