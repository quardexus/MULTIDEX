# Rust — multidex.rust/http

A ready projects.plan for the pinned compiler's native target lists this topic. The environment needs rustc, Cargo, the matching standard library and
the platform linker/SDK. A rustup proxy alone is not the pin: the host resolves
the concrete SDK. Cross-target compilation requires a separately verified
profile and target libraries; a rustc language label is not that evidence.

Minimal template: Cargo.toml, Cargo.lock, src/main.rs, frontend assets and
icon.svg. Cargo.lock must be captured; metadata and Release build use --locked.
The selected package needs one binary, or package.default-run to identify one
of several bins. The host does not guess a workspace application or an arbitrary
output file. A pure Rust HTTP server can use std::net::TcpListener or locked
crate dependencies. Native shared dependencies need an explicit supported
runtime packaging profile; copying only the executable is not enough for them.

Read assigned PORT from std::env, implement root GET /health, GUI / and
business /api on one listener (Multidex reverse-proxies /v1/<app-name>/*
stripping that prefix without rewriting bodies or redirects), and honor
build/server's reverse-proxy, module-relative frontend URL (fetch('api/...'),
src="app.js" — never leading /api/... or /app.js), initialization and data
contracts. CWD is the package root. Embed assets with
include_str!/include_bytes! or use intended retained runtime assets; never
depend on source files removed by explicit omission.

Rust/Cargo are build SDKs, not requirements to run the native executable on
the destination. Sources default to include. Pass plan_ref/plan_revision with
apps.stage and apps.build, and expose useful module API ("1.0" or "1.1") methods
using app-api/app-tools.
