# Legacy QBOX 1 packages (no project plan)

Read this only to edit a QBOX 1 package: its sources.open receipt shows manifest.format_version "1.0", no provider_id/profile_id, and a source_availability note that the legacy package does not declare its editable project. Such a package builds without plan_ref; a QBOX 2 package (format_version "2.0") always needs its ready plan. Everything in build and build/server still applies; this topic adds only the older launch recipes and syntax. The planned stack profiles (stacks/<id>) do not have these restrictions.

## Older build paths

Direct apps.build with changes (without a staged draft) and a top-level search plus replacement pair for a single replace remain accepted for compatibility; never combine that pair with edits. Prefer staged drafts and edits. Legacy direct creation can reject a missing or blank icon with invalid_args before a candidate exists. A legacy direct build with an unchanged type alone may produce no package; follow each receipt and do not infer a build from a stage.

Existing signed web, native and server packages are edited from captured sources. For QBOX 1 only, an explicit runtime can create a Go or Node HTTP server, or add either backend to a web app under the same alias; omitting runtime preserves the package's runtime. The host writes launch metadata, manifests, signatures and paths. Never send runtime together with plan_ref: a plan owns its runtime.

## Go recipe

To add a Go backend, use runtime:{"kind":"go","entrypoint":".","targets":["windows-amd64","linux-amd64","darwin-arm64"]}. All three fields are required. entrypoint is the main package directory: "." or a clean relative directory such as "cmd/server", without a leading "./", traversal, absolute paths, flags or package patterns. targets contains one to three distinct targets from windows/linux/darwin and amd64/arm64, with at most one architecture per OS; include the current host target to install here. The host uses CGO_ENABLED=0 and must compile every selected target before signing. A fresh authored Go package also needs icon.svg and its frontend files. A migration uses the existing app alias and issued base_ref, keeps inherited files and installed data, and adds go.mod and the main package plus only the required frontend changes. This is a supported edit, not a reason to create a replacement app, request access to the Multidex core or ask again for authorization the user already gave.

The host records the recipe in signed runtime.go_build metadata, chooses executable paths and replaces the static-web launch configuration; do not write those fields. The Go process must then serve the existing frontend over HTTP on the host-assigned PORT (build/server has a minimal Go server); keeping index.html alone does not serve it. Omit runtime on repairs and later edits to inherit the recipe, or provide the complete runtime object to change its entrypoint or targets. Null, unknown runtimes, invalid paths or targets and several architectures for one OS return invalid_args. The field accepts no shell commands or build scripts and no reverse migration to a static web runtime.

For an existing executable package, inspect its manifest, go.mod and actual Go source. The host compiles with the installed Go toolchain into the declared executable targets: a signed runtime.go_build recipe supplies architecture and entrypoint, older packages keep these from their existing Go binaries and the oldest use the root main package. It rebuilds even for HTML-only edits because assets may be embedded, so keep the full source and go.mod in the candidate. Missing build sources or toolchain and compiler errors return diagnostics with a repairable candidate; an old executable is never reported as rebuilt. Existing node/php/script packages keep their command/runtime; native command-only packages without a declared executable map return unsupported_build_recipe. The host does not run build.py, npm scripts, go generate or shell build recipes; do not replace this path with provider scratch files or native provider tools.

## Node recipe

To create a Node backend or migrate a web app, use runtime:{"kind":"node","entrypoint":"server.js"} and omit targets. Honor an explicit Node request instead of substituting Go or a browser-only app. It requires the installed Node executable on PATH, not the Go toolchain. entrypoint is a clean, portable, package-relative ASCII path ending in .js, .cjs or .mjs, such as server.js or server/main.cjs: no leading ./, absolute paths, traversal, whitespace, flags or shell syntax. Supply that source file, your own icon.svg and the frontend files. The host writes the fixed node ./<entrypoint> command and packages the same sources for Windows, Linux and macOS; Node must also be installed on the destination. Keep platform-specific behavior explicit in the code.

The final build validates JavaScript syntax and the entrypoint's presence; it does not start the server, resolve imports, transpile TypeScript, run npm/custom build scripts or install dependencies. Use Node builtins and authored or vendored local JavaScript; do not assume external npm packages exist. A missing entrypoint, a syntax error or an unavailable Node runtime yields built:false with diagnostics and a repairable candidate_ref: stage the repair against it, then build the new draft. Omit runtime on repairs by default: inherited Node launch metadata and other files survive ordinary edits. An explicit runtime replacement refuses a package with legacy state_files so that persistence is not silently discarded; migrate that contract deliberately before changing its runtime.

Minimal Node server using builtins and an explicit frontend allowlist (use entrypoint:"server.cjs" for this CommonJS source):
```js
const http = require('node:http');
const fs = require('node:fs');
const path = require('node:path');
const {timingSafeEqual} = require('node:crypto');
const port = Number(process.env.PORT);
if (!Number.isInteger(port) || port < 1 || port > 65535) {
    throw new Error('valid host PORT required');
}
const page = fs.readFileSync(path.join(__dirname, 'index.html'));
const initToken = Buffer.from(process.env.DEXUS_INIT_TOKEN || '');
const server = http.createServer((req, res) => {
    let pathname;
    try { pathname = new URL(req.url, 'http://module.invalid').pathname; }
    catch { res.writeHead(400); res.end(); return; }
    if (pathname === '/_dexus/init') {
        if (req.method !== 'POST' || !initToken.length) {
            res.writeHead(404); res.end(); return;
        }
        const supplied = Buffer.from(req.headers['x-dexus-init-token'] || '');
        if (supplied.length !== initToken.length || !timingSafeEqual(supplied, initToken)) {
            res.writeHead(401); res.end(); return;
        }
        let size = 0;
        const chunks = [];
        req.on('data', chunk => { size += chunk.length; if (size <= 65536) chunks.push(chunk); });
        req.on('error', () => { if (!res.headersSent) res.writeHead(400); res.end(); });
        req.on('end', () => {
            if (size > 65536) { res.writeHead(413); res.end(); return; }
            let parameters;
            try { parameters = JSON.parse(Buffer.concat(chunks).toString('utf8')); }
            catch { res.writeHead(400); res.end(); return; }
            if (!parameters || typeof parameters !== 'object' || Array.isArray(parameters)) {
                res.writeHead(400); res.end(); return;
            }
            // This example has no configurable settings. Validate/apply your own keys here.
            if (Object.keys(parameters).length) { res.writeHead(422); res.end(); return; }
            res.writeHead(204); res.end();
        });
        return;
    }
    if (req.method === 'GET' && pathname === '/health') {
        res.writeHead(200, {'Content-Type': 'application/json'});
        res.end('{"ok":true}'); return;
    }
    if (req.method !== 'GET' || pathname !== '/') {
        res.writeHead(404); res.end(); return;
    }
    res.writeHead(200, {'Content-Type': 'text/html; charset=utf-8'});
    res.end(page);
});
server.requestTimeout = 5000;
server.headersTimeout = 5000;
server.listen(port, '127.0.0.1');
```
Add the requested backend behavior and only explicit frontend asset routes. Use process.env.MULTIDEX_APP_DATA_DIR for persistent data and keep all tokens server-side (build/server). HTTP tool handlers follow app-tools; a runtime recipe alone does not implement them. Distinguish syntax-validated, installed and runtime-verified outcomes.

## Older readiness probes

QBOX 2 records /health in its signed launch contract. For older packages the shell's managed GUI startup probes module-relative api/version, health and api/health in that compatibility order, and a 2xx answer signals readiness. Existing /api/version and /api/health handlers remain supported and need not be renamed; new servers expose /health.
