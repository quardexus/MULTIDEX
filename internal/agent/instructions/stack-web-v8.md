# Static Web — multidex.web/static

A ready projects.plan with backend:false lists this topic. Use its plan_ref
and plan_revision with apps.stage and apps.build. No backend runtime or SDK is
needed. Exact targets still belong to the plan: a portable source
tree is not proof that its UI was tested on every OS/browser.

Minimal file template: index.html, browser-ready app.js, styles.css, a distinct
currentColor icon.svg, and local translations. JavaScript modules and assets
use relative paths. This profile packages those bytes; it does not run npm,
transpile TypeScript, or invoke a frontend framework's build script. Supply
already built browser assets or choose a registered build profile that actually
supports the requested framework. Do not ship TS source as executable browser JS.

The host serves the GUI at /modules/<app-name>/ (or /_multidex/frame/<key>/modules/<app-name>/ over LAN/tunnel) and injects mdx context/SDK. Keep all script, stylesheet and asset URLs relative (app.js, styles.css — never leading /app.js), avoid history.pushState to root paths and <base> (blocked by CSP), and guard any localStorage access with try/catch for opaque network frames. Apply the
initial theme/language and keep onContextChange subscribed; app-popups has
the exact rules. Static Web has no assigned PORT, module /health or /api listener;
build/server applies only to backend profiles.

Optional declared frame API methods use module API ("1.0" or "1.1") and mdx.registerTool.
Read app-api/app-tools when useful features should be callable by the main
agent or other modules. A visible button is not a declared API. Included sources
are the default; explicit omission never removes JS/CSS/images needed at runtime.
