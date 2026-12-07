// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// admin_gate.go withholds the Multidex frontend from clients that have not
// authenticated yet. The API is gated in remote_auth.go; this file gates the
// interface itself.
//
// Why: hiding the shell behind an in-page overlay is not protection. The whole
// application was already delivered to the browser, so deleting the overlay
// element in the inspector revealed it. When a client must present the admin
// token, it now receives one self-contained page with a single field — no shell,
// no application JavaScript, no styles from the app, nothing underneath. The
// real UI is served only after POST /api/v1/auth/session issues a session cookie.
package api

import (
	"crypto/rand"
	"encoding/base64"
	"html/template"
	"net/http"
	"strings"
)

// adminGatePage is intentionally standalone: no external assets, so nothing of
// the frontend leaks through it, and it keeps working before any of the app's
// files are authorized.
var adminGatePage = template.Must(template.New("gate").Parse(`<!doctype html>
<html lang="{{.Language}}" dir="{{.Direction}}"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="color-scheme" content="dark">
<title>Multidex</title>
<style nonce="{{.Nonce}}">
  :root { color-scheme: dark }
  * { box-sizing: border-box }
  body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center;
         background:#0a0e14; color:#deecff; font:14px/1.55 "Segoe UI",Roboto,system-ui,sans-serif }
  main { width:100%; max-width:380px; padding:26px 24px; border-radius:12px;
         border:1px solid rgba(0,231,255,.14); background:rgba(255,255,255,.02) }
  h1 { margin:0 0 6px; font-size:17px; letter-spacing:.02em }
  p { margin:0 0 18px; color:#8fa3bf; font-size:13px }
  label { display:block; margin:0 0 6px; color:#b9c9dd; font-size:13px }
  input { width:100%; padding:10px 12px; border-radius:8px; border:1px solid rgba(0,231,255,.18);
          background:#070a0f; color:#deecff; font-size:14px }
  input:focus { outline:none; border-color:rgba(0,231,255,.55) }
  button { width:100%; margin-top:12px; padding:10px 12px; border:0; border-radius:8px;
           background:#00b3c4; color:#04121a; font-size:14px; font-weight:600; cursor:pointer }
  button:disabled { opacity:.6; cursor:default }
  .err { margin:12px 0 0; color:#ff5f78; font-size:13px; min-height:1em }
</style>
</head><body>
<main>
  <h1>Multidex</h1>
  {{if .Configured}}
  <p>{{.Prompt}}</p>
  <form id="f" autocomplete="on">
    <label for="k">{{.AdminKey}}</label>
    <input id="k" type="password" autocomplete="current-password" placeholder="{{.AdminKey}}" autofocus>
    <button id="b" type="submit">{{.Unlock}}</button>
  </form>
  <p class="err" id="e" role="alert" aria-live="polite"></p>
  <script nonce="{{.Nonce}}">
    const f = document.getElementById('f'), k = document.getElementById('k'),
          b = document.getElementById('b'), e = document.getElementById('e');
    f.addEventListener('submit', async (ev) => {
      ev.preventDefault();
      const token = k.value.trim();
      if (!token) { k.focus(); return; }
      b.disabled = true; e.textContent = '';
      try {
        const r = await fetch('/api/v1/auth/session', {
          method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ token }),
        });
        if (!r.ok) {
          // Only a rejected key is the user's mistake; other failures keep the
          // server's own diagnostic instead of a misleading "wrong key".
          const d = r.status === 401 ? {} : await r.json().catch(() => ({}));
          e.textContent = r.status === 401 ? '{{.WrongKey}}' : (d.error || 'HTTP ' + r.status);
          b.disabled = false; k.select();
          return;
        }
        location.replace('/');
      } catch (_) {
        e.textContent = '{{.NetworkError}}';
        b.disabled = false;
      }
    });
  </script>
  {{else}}
  <p>{{.Unconfigured}}</p>
  {{end}}
</main>
</body></html>`))

// serveAdminGate answers a request for the frontend when the client has not
// authenticated, and reports whether it handled the request. API and module
// routes are not its business: remote_auth.go already answers those with 401,
// and public routes (peer catalogs, health) must stay reachable.
func (s *Server) serveAdminGate(w http.ResponseWriter, r *http.Request) bool {
	if !s.clientNeedsAdminToken(r) || s.remoteAuthorized(r) {
		return false
	}
	p := r.URL.Path
	// Installed documents run on a-<lineage>.localhost and load these bounded
	// platform-owned scripts before any app code. They are already the exact
	// bounded exception enforced by app-scope authorization. Do not let the
	// broader frontend gate intercept the local subresource first, otherwise
	// the SDK and debug bridge are replaced by a 401 JSON response inside an
	// otherwise valid isolated frame.
	if requestUsesModuleHost(r) && requestIsLoopback(r) && !requestIsForwarded(r) &&
		requestLooksLikeBrowser(r) && methodIsSafe(r.Method) &&
		(p == "/js/sdk/multidex-app.js" || p == "/js/app-runtime-debug.js" || p == "/js/native-selects.js") {
		return false
	}
	if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/") ||
		strings.HasPrefix(p, "/modules/") || p == "/health" {
		return false
	}

	// Documents get the form; every other asset is refused outright so no part
	// of the application is delivered to an unauthenticated client.
	if !requestWantsDocument(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="multidex-admin"`)
		jsonErr(w, "unauthorized: admin token required", http.StatusUnauthorized)
		return true
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	pageCopy := localizedAdminGateCopy(r.Header.Get("Accept-Language"))
	pageCopy.Configured = s.adminToken != ""
	nonceBytes := make([]byte, 18)
	if _, err := rand.Read(nonceBytes); err != nil {
		jsonErr(w, "admin gate unavailable", http.StatusInternalServerError)
		return true
	}
	pageCopy.Nonce = base64.RawURLEncoding.EncodeToString(nonceBytes)
	w.Header().Set("Content-Language", pageCopy.Language)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'nonce-"+pageCopy.Nonce+
		"'; script-src 'nonce-"+pageCopy.Nonce+"'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Add("Vary", "Accept-Language")
	// 401 keeps the truth in the status line: this page is the refusal, not the
	// application. Browsers render the body regardless.
	w.WriteHeader(http.StatusUnauthorized)
	_ = adminGatePage.Execute(w, pageCopy)
	return true
}

// requestWantsDocument reports whether the browser is navigating (so a page is
// the useful answer) rather than fetching a subresource.
func requestWantsDocument(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" {
		return dest == "document" || dest == "iframe" || dest == "frame"
	}
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		return true
	}
	// No usable hints (curl, a bare probe): only the shell entry points.
	p := r.URL.Path
	return p == "/" || strings.HasSuffix(p, ".html")
}
