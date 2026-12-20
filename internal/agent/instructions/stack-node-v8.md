# JavaScript / TypeScript — multidex.node/http

A ready projects.plan lists this topic. Pass its plan_ref and plan_revision
to apps.stage and apps.build; the legacy runtime:{kind:"node"} route is a
different QBOX 1 syntax-validation path. This planned profile pins Node and npm,
installs locked runtime dependencies, and preserves a managed runtime directory.

Minimal template: server.cjs (CommonJS), server.mjs (ES modules), or a chosen
TS/TSX/JSX entrypoint; index.html, styles.css, app.js and icon.svg. With external
dependencies include package.json and npm package-lock.json v2/v3 containing
exact versions and integrity. The host runs pinned npm ci with lifecycle
scripts and bin links disabled. Workspaces, file/Git dependencies, packages
requiring install scripts and arbitrary npm build scripts need a separate
verified profile. Do not claim that installing a dependency also ran its script.

JS retains authored file structure. TS/TSX/JSX is bundled by the host, with
external npm dependencies supplied separately. A tsconfig must be self-contained
JSON without external extends. A Node language label does not mean every Next,
Vite, Electron or other framework build workflow is implemented; inspect the
actual profile and outputs before choosing it.

Read build/server for the shared HTTP and reverse-proxy contract: process.env.PORT
is host assigned, Multidex proxies /v1/<app-name>/* to this listener stripping
the prefix without rewriting bodies or redirects, GET /health at the root
returns 2xx only when ready, GUI is /, and business endpoints are /api.
Parse URL pathname, allowlist static assets, call backend/assets from the
frontend only via module-relative URLs (fetch('api/...'), src="app.js" — never
leading /api/... or /app.js), avoid HTML Content-Encoding and root-absolute
redirects, and never expose the whole package directory. Persistent data uses
MULTIDEX_APP_DATA_DIR. No manually launched backend or hardcoded port.

Node remains a runtime requirement on the destination. Pure JS/TS packages without native addons or native binaries automatically target all OS/architecture platforms in one build; packages with native .node addons or native binaries remain bound to the build host OS and can add other OS targets on those hosts using preserve_targets. Source omission keeps the JS, bundled output and dependencies necessary to execute. Declare useful module API ("1.0" or "1.1") methods for agent/intermodule calls using app-api/app-tools; private /api routes alone are not those declarations.
