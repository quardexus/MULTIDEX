

const DEFAULT_TIMEOUT_MS = 30_000;
// Account handlers share a 60 s IAM budget; allow their final local response to arrive.
const PROFILE_TIMEOUT_MS = 65_000;

function requestTimeout(url) {
  return /^\/api\/v1\/profile(?:[/?#]|$)/.test(url) ? PROFILE_TIMEOUT_MS : DEFAULT_TIMEOUT_MS;
}

// Correlation/idempotency identity, not an authentication credential. On a
// LAN HTTP origin randomUUID is unavailable but getRandomValues still works.
export function createRequestID() {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  if (globalThis.crypto?.getRandomValues) {
    const bytes = globalThis.crypto.getRandomValues(new Uint8Array(16));
    bytes[6] = (bytes[6] & 0x0f) | 0x40;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    const hex = [...bytes].map(value => value.toString(16).padStart(2, '0')).join('');
    return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
  }
  return `window-${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
}

// One opaque identity per JavaScript context. It is intentionally never
// persisted: EventSource reconnects reuse it, while a reload/new window gets
// a new identity. The server's registry is therefore exactly its live SSEs.
export const eventWindowID = createRequestID();



let _es = null;
let _connectedOnce = false;
let nativeEventWindowID = '';
// Native identity comes from the trusted host binding, before opening this
// document's first SSE. The backend derives and enforces the module scope.
export function configureEventWindow({nativeWindowID = ''} = {}) {
  if (_es) throw new Error('Event window identity is already connected');
  if (nativeWindowID && !/^[a-f0-9]{32}$/.test(nativeWindowID)) throw new Error('Invalid native window identity');
  nativeEventWindowID = nativeWindowID;
}
const _handlers = {};

// Only events with listen() handlers belong here. `connected` lets the shell
// reconcile authoritative state after EventSource reconnects without replay.
// `sharing_changed` remains intentionally unconsumed: each window refreshes
// sharing after its own actions.
const SSE_EVENTS = [
  'connected',
  'agent_session_changed',
  'module_status_changed',
  // A call waits for a module frame that no window has ready.
  'module_frame_reload',
  // Another window's frame now owns the module; older frames freeze.
  'module_frame_taken',
  'module_dependencies',
  'module_installed',
  'module_version_deleted',
  'module_uninstalled',
  'module_groups_changed',
  'debug_ui_action',
  'bus_nudge',
  'bus_event',
  'bus_approval_required',
  'bus_grant_required',
  'bus_consent_required',
  'bus_grant_changed',
  'bus_permissions_changed',
  'bus_frame_start_required',
  'bus_registry_changed',
  // Devices of the owner, their orders, tasks and models changed.
  'plexus_changed',
  'peer_paired',
  'peer_removed',
  // Background startup signature progress changed.
  'startup_verify',
  // Named SSE events reach the page only when explicitly subscribed:
  // the self-update progress bar feeds on this one.
  'self_update',
  // Remote-store download progress, per install; the store tile's Install
  // button fills from it.
  'sharing_install',
  // IAM user profile session and OAuth handoff updates.
  'profile_changed',
  'profile_oauth_update',
  // A longer look at the protected files found something.
  'secret_status_changed',
  // This installation's publisher key as the account sees it (attested or why not).
  'publisher_attestation',
];

let _esReconnectTimer = 0;
let _esReconnectDelay = 1000;

function ensureEventSource() {
  if (_es && _es.readyState !== EventSource.CLOSED) return _es;

  const nativeQuery = nativeEventWindowID ? `&native_window_id=${encodeURIComponent(nativeEventWindowID)}` : '';
  _es = new EventSource(`/api/v1/events?window_id=${encodeURIComponent(eventWindowID)}${nativeQuery}`);
  _es.onopen = () => { _esReconnectDelay = 1000; };
  _es.onerror = () => {
    if (_es?.readyState === EventSource.CLOSED && !_esReconnectTimer) {
      const delay = _esReconnectDelay;
      _esReconnectDelay = Math.min(_esReconnectDelay * 2, 30_000);
      _esReconnectTimer = setTimeout(() => {
        _esReconnectTimer = 0;
        ensureEventSource();
      }, delay);
    }
  };

  SSE_EVENTS.forEach(name => {
    _es.addEventListener(name, (e) => {
      let payload;
      try { payload = JSON.parse(e.data); } catch (_) { return; }
      // A listener added after the first connection must still recognize a reconnect.
      const initial = name === 'connected' && !_connectedOnce;
      if (name === 'connected') _connectedOnce = true;
      // A listener may fail or unsubscribe itself; the others still hear.
      for (const handler of [...(_handlers[name] || [])]) {
        try { handler(name === 'connected' ? { payload, initial } : { payload }); } catch (error) { console.error(error); }
      }
    });
  });

  return _es;
}



export function csrfHeaders() {
  const prefix = 'multidex_csrf=';
  const value = document.cookie.split(';').map(part => part.trim()).find(part => part.startsWith(prefix));
  if (!value) return {};
  try {
    return { 'X-Multidex-CSRF': decodeURIComponent(value.slice(prefix.length)) };
  } catch (_) {
    return {};
  }
}



export function listen(eventName, handler) {
  if (!_handlers[eventName]) _handlers[eventName] = [];
  _handlers[eventName].push(handler);
  ensureEventSource();
  return () => {
    const arr = _handlers[eventName];
    if (arr) {
      const i = arr.indexOf(handler);
      if (i !== -1) arr.splice(i, 1);
    }
  };
}



export async function api(method, url, body = null, timeoutMs = requestTimeout(url)) {
  const controller = new AbortController();
  // The reason is what a caller's error toast will say. A bare abort() surfaces
  // as the browser's "signal is aborted without reason", which explains nothing.
  let timedOut = false;
  const tid = Number.isFinite(timeoutMs) && timeoutMs > 0 ? setTimeout(
    () => {
      timedOut = true;
      controller.abort(new DOMException(`request timed out after ${Math.round(timeoutMs / 1000)}s`, 'TimeoutError'));
    },
    timeoutMs,
  ) : null;

  const init = {
    method,
    headers: { 'Content-Type': 'application/json', ...csrfHeaders() },
    signal: controller.signal,
  };

  if (body && method !== 'GET' && method !== 'HEAD') {
    if (typeof FormData !== 'undefined' && body instanceof FormData) {
      delete init.headers['Content-Type'];
      init.body = body;
    } else init.body = JSON.stringify(body);
  }

  try {
    const resp = await fetch(url, init);
    if (!resp.ok) {
      const err = await resp.json().catch(() => ({}));
      // Remote/tunneled access with MULTIDEX_ADMIN_TOKEN: the server wants
      // the admin key. Let the auth gate (ui/auth.js) show the unlock
      // overlay; the call itself still fails so callers keep their flow.
      if (resp.status === 401) {
        window.dispatchEvent(new CustomEvent('mdx-auth-required', { detail: err }));
      }
      const failure = new Error(err.error || `HTTP ${resp.status}`);
      // Preserve structured decision responses for the small number of flows
      // that need trusted UI input. Existing callers still receive an Error
      // with the same message, while source admission can inspect the verified
      // key without parsing human-facing text.
      failure.status = resp.status;
      failure.code = err.code || '';
      failure.details = err;
      throw failure;
    }
    // Authoritative reconciliation endpoints use 204 for "no retained
    // state". Treat it as an empty result instead of making every caller
    // special-case JSON parsing of an intentionally empty body.
    if (resp.status === 204) return null;
    return await resp.json();
  } catch (err) {
    // A timeout always reaches callers as the TimeoutError it was, also from an
    // engine that rejects an aborted fetch with its own AbortError: the profile
    // dialog tells a hung service from other failures by it.
    if (timedOut && err?.name !== 'TimeoutError') throw controller.signal.reason;
    throw err;
  } finally {
    clearTimeout(tid);
  }
}
