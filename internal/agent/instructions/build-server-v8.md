# HTTP server contract of a Multidex app

Read this for every app with a server: a planned backend profile (Node, Go, Python, PHP, .NET, Java/Kotlin, Rust, C/C++), a container target, an existing command-based server or a web-to-backend migration. A static web app without a backend does not need it.

## Listener, reverse proxy and URLs

Multidex launches the server, assigns PORT and reverse-proxies `/v1/<app-name>/*` to its loopback listener (`http://127.0.0.1:<PORT>/*`), **stripping the `/v1/<app-name>` prefix** before the request reaches your backend. On desktop the iframe loads at `http://a-<hash>.localhost:<host-port>/v1/<app-name>/`; over LAN/tunnel it loads inside an opaque sandbox at `/_multidex/frame/<key>/v1/<app-name>/`. The proxy never rewrites root-leading URLs (`/api/...`, `/app.js`), JS/JSON payloads or `Location` headers, and does **not** send `X-Forwarded-Prefix`.

Serve both the frontend and its API on this one assigned PORT. Never ask the user to start another backend, substitute a manually started localhost backend or hardcode a port. Container servers bind `0.0.0.0` on the assigned PORT.

Because the backend sees stripped paths while the browser lives under `/v1/<app-name>/`, keep backend routes and frontend URLs asymmetric:
- **Backend routes (stripped)**: register `/`, `/health`, `/api/...` and static assets (`/app.js`, `/styles.css`) at the server root.
- **Frontend URLs (ALWAYS module-relative)**: capture `const APP_BASE = new URL('./', window.location.href)` once at startup and resolve every API, asset and download URL against it — for example `fetch('health')`, `fetch('api/items')`, `fetch(new URL('api/items', APP_BASE))`, `<script src="app.js">`, `<link rel="stylesheet" href="styles.css">`, `<img src="logo.png">`. When a backend returns download/asset paths in JSON, return module-relative paths (`"api/files/1"`, not `"/api/files/1"`). When using a frontend bundler (Vite/Webpack/esbuild), configure relative asset paths (`./assets/...`, e.g. `base: './'`), never `/assets/...`.
- **NEVER use leading-slash or host-root URLs in frontend code**: `fetch('/health')`, `fetch('/api/items')`, `<script src="/app.js">`, `<link href="/styles.css">`, `window.location.origin + '/health'` and `window.location.origin + '/api/...'` escape `/v1/<app-name>/`, hit the Multidex host root, skip automatic `X-Multidex-App-Token` injection and fail with `403 Forbidden` or `404`. Never call `http://127.0.0.1:8787` or any hardcoded port (that bypasses the managed server and fails in isolated/remote frames). Never emit a `<base>` element (the frame CSP sets `base-uri 'none'`) or register a Service Worker (blocked with `403`).
- **SPA routing**: `window.location.pathname` inside Multidex is `/v1/<app-name>/` (or `/_multidex/frame/<key>/v1/<app-name>/`), never `/`. Do not match `location.pathname === '/'` or call `history.pushState(..., '/items/1')`: removing `/v1/<app-name>/` breaks reloads and every subsequent relative `fetch`. Use hash routing (`#/items/1`) or in-memory view state.
- **No `Content-Encoding` on HTML documents**: Multidex strips `Accept-Encoding` on HTML document requests so it can inject the `mdx` SDK, and rejects `2xx` HTML responses that carry `Content-Encoding` (`gzip`, `br`, `deflate`) with `502 Bad Gateway`. Never enable compression middleware on HTML documents.
- **No root-absolute `3xx` redirects**: Multidex rejects HTML document `3xx` redirects whose `Location` escapes `/v1/<app-name>/` (such as `Location: /` or `Location: /login`) with `502 Bad Gateway`. Use relative redirects (`./login`) or handle navigation in JSON/UI state.

## Readiness, query parameters and proxy constraints

Expose a fast, side-effect-free `GET /health` at the backend root. The signed QBOX 2 launch contract records `/health` as the canonical readiness probe; return `503` while initialization prevents the app from serving its intended UI/API. Put application-specific HTTP methods under `/api/...`, serve the frontend at `/` and assets at their own document paths. These are module-relative backend routes, not host `/api/v1` routes or declared MDX tools (a private UI HTTP API needs no `api` declaration merely to serve its own UI). An arbitrary private endpoint or an open TCP port alone is not readiness; without a successful probe the shell times out and stops the attempted start.

Route by the parsed URL pathname, not the complete request URL. Multidex adds document query parameters such as `__multidex_app`, `__multidex_cap`, `__multidex_theme`, `__multidex_lang`, `__multidex_reload` and `__multidex_debug`; they must not turn `'/'` into a `404`. Never log or reflect capability query values. Successful HTML documents served through the module proxy receive the same injected `mdx` SDK as static web apps, so the theme and language bootstrap (`app-popups`) applies to every server stack. A direct localhost preview does not reproduce that integration. Allowlist the frontend files you serve: never expose the package directory, source files, manifests or user data through a generic file server.

Account for proxy security boundaries in both desktop (`a-<hash>.localhost`) and remote LAN/tunnel (opaque sandbox, `origin: "null"`) frames:
- **Headers**: the injected `mdx` SDK automatically attaches `X-Multidex-App-Token` to same-module `fetch()` and `XMLHttpRequest` calls (only when the URL stays under `/v1/<app-name>/`). In opaque frames, CORS preflight allows only `Content-Type` and `X-Multidex-App-Token` — never send custom request headers (`Authorization`, `X-Requested-With`, `X-CSRF-Token`, `X-API-Key`, `X-Custom-*`) from browser `fetch()` to your backend, or remote access fails with `403`.
- **SSE & WebSockets**: `EventSource` cannot send `X-Multidex-App-Token`; for server-sent streaming use `fetch('api/stream')` and read `response.body.getReader()`. For WebSockets resolve against `APP_BASE` (`http` -> `ws`), never a hardcoded port, and note that opaque LAN/tunnel frames reject `Upgrade: websocket` (`400`) — provide HTTP or streaming-`fetch` fallback when remote access matters.
- **Cookies & browser storage**: `Set-Cookie` is stripped on proxied/opaque responses, and `localStorage`/`IndexedDB` throw `SecurityError` in opaque (`origin: "null"`) frames. Persist real app state on the backend under `MULTIDEX_APP_DATA_DIR`, and guard any optional browser cache with `try/catch`.

## Engine initialization: POST /_dexus/init

When a server receives configured Dexus parameters, implement `POST /_dexus/init` on the same listener. In Go, register it with its method, `"POST /_dexus/init"`: a method-less `"/_dexus/init"` next to a `"GET /"` route makes `http.ServeMux` panic at start, so the app never runs. Dexus sends the stored parameters object only when it is non-null; an empty `{}` still triggers delivery, whereas absent or null parameters do not. Delivery may be retried. Before reading or applying the body, require a nonempty `DEXUS_INIT_TOKEN` environment value and an exact `X-Dexus-Init-Token` header match; compare equal-length tokens in constant time. With no environment token disable this endpoint; reject missing or wrong headers and keep every init token server-side. Bound the body size and request time, validate the supported configuration before applying it and reply 2xx only after acceptance. Repeated identical init must be safe: replace the validated configuration instead of repeating business effects. The example below supports no configurable settings: it acknowledges `{}` and rejects unsupported keys; preserve and implement an existing app's real parameter schema instead of copying that empty schema over it. The init endpoint is an engine-to-module control channel, blocked through `/v1/<app-name>/_dexus/init`; never call it from browser code. Init delivery and port readiness are separate: running proves a listener, not a working UI or applied parameters, and an init warning alone does not prove that an otherwise parameterless app is broken.

Modules declaring interactive console support under Multidex standard version 1.1 may also expose a fast, read-only `GET /_dexus/console` probe on the same listener returning JSON such as `{"protocol_version":"1.1","supported":true,"mode":"native","renderer":"pseudographic","features":["sessions","agents"]}`. Multidex caches this probe per running process and combines it with the signed manifest declaration.

## Process environment and data

Native code starts in its package or publish directory (the stack topic names it). Store persistent user data under `MULTIDEX_APP_DATA_DIR` (create it if necessary) and disposable caches under `MULTIDEX_APP_RUNTIME_DIR`; a container uses its provided data directory, never a host path or Docker socket. Never write user data into the signed package, embed it or copy it through source changes. `MULTIDEX_URL` and `MULTIDEX_APP_TOKEN` identify the host and scoped app access; `MULTIDEX_BUS_TOKEN` authenticates incoming bus calls. Keep these tokens on the server. HTTP capabilities follow `app-tools`, host API calls `app-integration`.

## Minimal Go server (other stacks implement the same routes)

It serves an embedded frontend allowlist, `/health` and the init endpoint; add the requested backend behavior and only the frontend paths you actually use:
```go
package main

import (
    "crypto/subtle"
    "embed"
    "encoding/json"
    "io"
    "log"
    "net/http"
    "os"
    "strconv"
    "time"
)

//go:embed index.html
var frontend embed.FS

func main() {
    port := os.Getenv("PORT")
    number, err := strconv.Atoi(port)
    if err != nil || number < 1 || number > 65535 {
        log.Fatal("valid host PORT required")
    }
    mux := http.NewServeMux()
    initToken := os.Getenv("DEXUS_INIT_TOKEN")
    mux.HandleFunc("POST /_dexus/init", func(w http.ResponseWriter, r *http.Request) {
        if initToken == "" { http.NotFound(w, r); return }
        supplied := r.Header.Get("X-Dexus-Init-Token")
        if subtle.ConstantTimeCompare([]byte(supplied), []byte(initToken)) != 1 {
            http.Error(w, "unauthorized", http.StatusUnauthorized); return
        }
        body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 65536))
        if err != nil { http.Error(w, "invalid init body", http.StatusRequestEntityTooLarge); return }
        var parameters map[string]json.RawMessage
        if json.Unmarshal(body, &parameters) != nil || parameters == nil {
            http.Error(w, "JSON object required", http.StatusBadRequest); return
        }
        // This example has no configurable settings. Validate/apply your own keys here.
        if len(parameters) != 0 { http.Error(w, "unsupported settings", http.StatusUnprocessableEntity); return }
        w.WriteHeader(http.StatusNoContent)
    })
    mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write([]byte(`{"ok":true}`))
    })
    mux.Handle("/", http.FileServer(http.FS(frontend)))
    server := &http.Server{
        Addr: "127.0.0.1:" + port, Handler: mux,
        ReadHeaderTimeout: 5 * time.Second,
        ReadTimeout: 5 * time.Second,
    }
    log.Fatal(server.ListenAndServe())
}
```
And in `index.html` / `app.js`, resolve every asset and API URL relative to the module root (never leading `/`):
```html
<link rel="stylesheet" href="styles.css">
<script type="module" src="app.js"></script>
<script>
const APP_BASE = new URL('./', window.location.href);
const apiUrl = path => new URL(path.replace(/^\/+/, ''), APP_BASE);
// Calls /v1/<app-name>/api/items (desktop) or /_multidex/frame/<key>/v1/<app-name>/api/items (remote):
// const res = await fetch(apiUrl('api/items'));
</script>
```
For this root main package `go.mod` can begin with `module local.example/my-app` and `go 1.22`; use the app's own module name. Include the entry document at its expected route if it is not `index.html`. A static file server alone does not add the requested backend functionality.

When result review is enabled or requested, test through the module proxy with document query parameters, exercise the affected relative API paths and inspect relevant init failures as well as process readiness.
