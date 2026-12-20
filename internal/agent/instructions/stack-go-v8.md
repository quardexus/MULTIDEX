# Go — multidex.go/http

A ready projects.plan lists this topic; its exact targets come from the
profile's advertised capabilities, not one architecture inferred from an OS name. The host pins the
Go SDK, uses CGO_ENABLED=0 and builds every chosen target before packaging.
Cross-building is not cross-running or proof of a target OS test.

Minimal template: go.mod, main.go (or a chosen main package directory such as
cmd/server), frontend files and icon.svg. Include go.sum for external modules.
The host uses module-aware builds with the selected toolchain and isolated
module/build caches. Native cgo dependencies, arbitrary build scripts and
toolchain upgrades requested implicitly by go.mod need another verified profile.

Implement net/http on the assigned os.Getenv("PORT"), a fast root GET /health,
GUI / and business /api routes (Multidex reverse-proxies /v1/<app-name>/*
stripping that prefix without rewriting bodies or redirects). Embed an explicit
frontend allowlist with go:embed or serve only intended runtime files, and keep
all frontend asset/API URLs module-relative (fetch('api/...'), src="app.js" —
never leading /api/... or /app.js). Source omission must not remove runtime
data; embedded assets remain inside the actual compiled binary. The launch CWD
is the package root. Read build/server for the full reverse-proxy contract,
query parameters, conditional authenticated /_dexus/init and local storage (it
has a minimal Go server and frontend snippet).

Go is a build SDK requirement, not a runtime installation requirement for the
resulting native executable. Do not ask the target user to install Go to run it.
Supply plan_ref and plan_revision with apps.stage and apps.build and preserve
the receipt's source policy. Prefer useful declared module API ("1.0" or "1.1")
methods for agent and intermodule integration; read app-api rather than
inventing a new API version.
