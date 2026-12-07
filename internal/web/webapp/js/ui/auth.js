// Admin authentication handoff for remote access.
//
// There is deliberately no unlock form in this file. A client that must present
// the admin key never receives the application at all: the server answers such
// a request with one self-contained token page and nothing else (see
// internal/api/admin_gate.go). Drawing a form over an already-loaded interface
// was the old design and it protected nothing — the whole application was
// sitting underneath, one inspector click away.
//
// So when a running session loses its authorization (the admin session cookie
// expired or was revoked mid-use), this module hands the decision back to the
// server: it verifies with /api/v1/auth/session that authentication really is
// required, then reloads. The reload arrives at the server, which serves the
// token page instead of the application. A 401 that is not about admin
// authentication (the capability bus, for example, is local-only even in open
// mode) must not trigger that, or the page would reload in a loop.
let handling = false;

export function initAuthGate() {
  window.addEventListener('mdx-auth-required', (event) => handleUnauthorized(event));
}

async function handleUnauthorized(event) {
  if (handling) return;
  handling = true;
  try {
    const state = await probeSession();
    if (state && state.required && !state.authenticated) {
      // Let the server decide what this client may see.
      location.reload();
      return;
    }
    // This client is fine for ordinary administration, so the refusal belongs to
    // one route that is stricter than the rest — the capability bus is limited to
    // the local user even in open mode. Background probes hit it on load, and
    // shouting about admin tokens there only confuses: whoever made the call
    // reports its own failure if it matters.
    console.warn('request refused for this client:', event?.detail?.error || 'unauthorized');
  } finally {
    handling = false;
  }
}

async function probeSession() {
  try {
    // Raw fetch: api() would re-dispatch mdx-auth-required and recurse.
    const resp = await fetch('/api/v1/auth/session', { headers: { Accept: 'application/json' } });
    if (!resp.ok) return null;
    return await resp.json();
  } catch (_) {
    return null;
  }
}
