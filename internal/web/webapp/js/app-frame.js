// One construction path for every installed-module frame. On the desktop the
// shell is canonicalized to 127.0.0.1 and the backend assigns each app an
// independent a-<hash>.localhost host on the same port: a real cross-origin
// boundary keeps parent DOM unreachable while allow-same-origin preserves
// per-app storage. Other authorized shells use an opaque sandbox and a
// backend-issued resource capability on their own origin. The global access
// setting is enforced by the backend. The server duplicates sandbox policy in CSP.
import { api, csrfHeaders } from './api.js';
import { applyUIContext } from './theme.js';
import { showAlertToast } from './components/alerts.js';

export const APP_FRAME_BASE_SANDBOX = 'allow-scripts allow-forms allow-modals allow-downloads';
export const APP_FRAME_ISOLATED_SANDBOX = `${APP_FRAME_BASE_SANDBOX} allow-same-origin`;

// The trusted shell, not the child document, owns frame-session lifetime.
// Keep only non-authorizing revocation handles here; app API bearer tokens are
// still handed directly to the isolated navigation and never retained in DOM.
const liveFrameSessions = new Map();
const FRAME_REVOCATION_TIMEOUT_MS = 2_000;
const FRAME_RENEWAL_TIMEOUT_MS = 5_000;

window.addEventListener('message', async event => {
  const message = event.data;
  if (message?.type !== 'multidex:frame:renew' && message?.type !== 'multidex:frame:alert') return;
  const key = sessionKey(message.app, message.session);
  const entry = liveFrameSessions.get(key);
  if (!entry?.frame?.isConnected || event.source !== entry.frame.contentWindow || event.origin !== entry.origin) return;
  if (message.type === 'multidex:frame:alert') {
    if (typeof message.text === 'string') showAlertToast(message.text, entry.appName, message.count);
    return;
  }
  if (typeof message.id !== 'string' || message.id.length > 80) return;
  const replyPort = entry.origin === 'null' ? event.ports?.[0] : null;
  // A transferred port belongs to the requesting document. Sending a bearer
  // with targetOrigin '*' could disclose it to a later iframe navigation.
  if (entry.origin === 'null' && !replyPort) return;
  const reply = message => replyPort ? replyPort.postMessage(message) : event.source.postMessage(message, entry.origin);
  const current = () => liveFrameSessions.get(key) === entry && entry.frame.isConnected && event.source === entry.frame.contentWindow;
  try {
    // A frame whose module another window took gets no new credential.
    if (entry.retired) {
      reply({type:'multidex:frame:renewed', id:message.id, app:entry.appName, session:entry.session, ok:false, retryable:false});
      return;
    }
    // The one live document shares one parent request. No application request
    // or handler invocation is replayed by this authentication exchange.
    if (!entry.renewal) {
      entry.renewal = renewAppFrameSession(entry).finally(() => { entry.renewal = null; });
    }
    const capability = await entry.renewal;
    if (!current()) return;
    reply({type:'multidex:frame:renewed', id:message.id, app:entry.appName,
      session:entry.session, ok:true, token:capability.token});
  } catch (error) {
    // A session the backend refuses to renew cannot recover in place: the
    // shell freezes it or replaces the frame, depending on the reason.
    const refusal = renewalRefusal(error);
    if (refusal) entry.retired = true;
    if (!current()) return;
    reply({type:'multidex:frame:renewed', id:message.id, app:entry.appName, session:entry.session, ok:false, retryable:!refusal});
    if (refusal) entry.onRetired?.(refusal);
  } finally {
    replyPort?.close();
  }
});

// Why a renewal was refused for good, or '' when it may be retried: lost
// replies, server errors, rate limits and an expired admin sign-in (401/403)
// recover by themselves. superseded: another window holds the module.
// revision: the installed module changed. unknown: the host forgot the frame,
// for example after a restart.
export function renewalRefusal(error) {
  const status = error?.status;
  if (!status || status >= 500 || [401, 403, 429].includes(status)) return '';
  return {frame_superseded: 'superseded', frame_origin: 'superseded', frame_revision: 'revision'}[error.code] || 'unknown';
}

async function renewAppFrameSession(entry) {
  const controller = new AbortController();
  entry.renewController = controller;
  const timeout = window.setTimeout(() => controller.abort(), FRAME_RENEWAL_TIMEOUT_MS);
  try {
    const response = await fetch(`/api/v1/app-frames/${encodeURIComponent(entry.appName)}/capability`, {
      method:'POST', headers:{'Content-Type':'application/json', ...csrfHeaders()},
      body:JSON.stringify({renew_session:entry.session}), credentials:'same-origin', signal:controller.signal,
    });
    // A proxy may refuse without JSON; only a success must be a capability.
    const capability = await response.json().catch(error => { if (response.ok) throw error; return null; });
    if (!response.ok || capability?.app !== entry.appName || capability.session !== entry.session ||
        frameLocation(capability)?.origin !== entry.origin ||
        (capability.resource_base || '') !== entry.resourceBase || typeof capability.token !== 'string' || !capability.token) {
      const error = new Error('Frame session could not be renewed');
      error.status = response.ok ? 409 : response.status;
      error.code = response.ok ? '' : String(capability?.code || '');
      throw error;
    }
    return capability;
  } finally {
    window.clearTimeout(timeout);
    if (entry.renewController === controller) entry.renewController = null;
  }
}

function sessionKey(appName, session) {
  return `${appName}\u0000${session}`;
}

// True when the current frame of this app holds a session the backend refused
// to renew, or one the shell froze because another window took the module:
// only a replacement frame can serve the app's tools again.
export function appFrameSessionRetired(appName, session = '') {
  if (session) {
    return !!liveFrameSessions.get(sessionKey(appName, session))?.retired;
  }
  for (const entry of liveFrameSessions.values()) {
    if (entry.appName === appName) return !!entry.retired;
  }
  return false;
}

// Another window's frame owns this app now. The document of this session
// gets no new credential; a replacement frame takes the app back.
export function retireAppFrameSession(appName, session) {
  const entry = liveFrameSessions.get(sessionKey(appName, session));
  if (!entry) return;
  entry.retired = true;
  entry.renewController?.abort();
}

async function sendFrameRevocation(appName, session, keepalive = false) {
  if (!/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(appName || '') ||
      !/^\d+\.[A-Za-z0-9_-]+$/.test(session || '')) return false;
  const controller = new AbortController();
  const timeout = window.setTimeout(() => controller.abort(), FRAME_REVOCATION_TIMEOUT_MS);
  try {
    const response = await fetch(`/api/v1/app-frames/${encodeURIComponent(appName)}/capability`, {
      method: 'DELETE',
      headers: { 'Content-Type': 'application/json', ...csrfHeaders() },
      body: JSON.stringify({ session }),
      credentials: 'same-origin',
      keepalive,
      signal: controller.signal,
    });
    return response.ok;
  } finally {
    window.clearTimeout(timeout);
  }
}

export function revokeAppFrameSession(appName, session) {
  if (!session) return Promise.resolve(false);
  liveFrameSessions.get(sessionKey(appName, session))?.renewController?.abort();
  liveFrameSessions.delete(sessionKey(appName, session));
  return sendFrameRevocation(appName, session, true).catch(() => false);
}

window.addEventListener('pagehide', () => {
  liveFrameSessions.forEach(({ appName, session }) => {
    liveFrameSessions.get(sessionKey(appName, session))?.renewController?.abort();
    void sendFrameRevocation(appName, session, true).catch(() => {});
  });
  liveFrameSessions.clear();
}, { once: true });

function desktopModuleShell() {
  return window.location.protocol === 'http:' && window.location.hostname === '127.0.0.1';
}

function isolatedModuleOrigin(host) {
  if (!desktopModuleShell() || !/^a-[0-9a-f]{32}\.localhost$/.test(host || '')) return null;
  const origin = new URL(window.location.origin);
  origin.hostname = host;
  return origin.origin;
}

function frameLocation(capability) {
  const isolatedOrigin = isolatedModuleOrigin(capability.host);
  if (isolatedOrigin) return { origin: isolatedOrigin, urlOrigin: isolatedOrigin, resourceBase: '' };
  const prefix = `/_multidex/frame/${capability.app}.${capability.session}.`;
  if (capability.host !== '' || !['http:', 'https:'].includes(window.location.protocol) ||
      typeof capability.resource_base !== 'string' || !capability.resource_base.startsWith(prefix) ||
      !/^[A-Za-z0-9_-]{43}$/.test(capability.resource_base.slice(prefix.length))) return null;
  return { origin: 'null', urlOrigin: window.location.origin, resourceBase: capability.resource_base };
}

export function configureAppFrame(frame, appName) {
  frame.setAttribute('sandbox', desktopModuleShell() ? APP_FRAME_ISOLATED_SANDBOX : APP_FRAME_BASE_SANDBOX);
  frame.setAttribute('referrerpolicy', 'no-referrer');
  frame.dataset.appName = appName;
  return frame;
}

// Minting and revoking frame sessions are asynchronous. Stamp the snapshot at
// the actual navigation, after those waits, so initial app code sees the
// current theme and language even if the user changed them during hand-off.
export function setAppFrameSource(frame, source) {
  const url = new URL(source, window.location.href);
  applyUIContext(url);
  frame.src = url.href;
  return url.href;
}

// The capability is minted by the compiled backend and is unique to this
// navigation. It is carried only in the module URL, stripped by the injected
// SDK before app code runs, and never stored in a shell DOM attribute.
// ifUnowned (an automatic recovery) fails with code frame_owned instead of
// taking the app from another window that still uses it.
export async function moduleFrameSource(appName, baseURL, options = {}) {
  const capability = await api(
    'POST',
    `/api/v1/app-frames/${encodeURIComponent(appName)}/capability`,
    options.nativeWindowID ? {native_window_id: options.nativeWindowID, ...(options.ifUnowned ? {if_unowned:true} : {})} : options.ifUnowned ? { if_unowned: true } : null,
  );
  if (capability?.app !== appName || typeof capability?.token !== 'string' || !capability.token ||
      typeof capability?.host !== 'string' || typeof capability?.session !== 'string' ||
      !/^\d+\.[A-Za-z0-9_-]+$/.test(capability.session)) {
    throw new Error('The backend did not issue a valid module-frame capability');
  }
  const target = frameLocation(capability);
  if (!target) throw new Error('The backend issued an invalid module-frame origin');
  const url = new URL(baseURL, window.location.href);
  const moduleOrigin = new URL(target.urlOrigin);
  url.protocol = moduleOrigin.protocol;
  url.host = moduleOrigin.host;
  url.pathname = target.resourceBase + url.pathname;
  options.frame?.setAttribute('sandbox', target.origin === 'null' ? APP_FRAME_BASE_SANDBOX : APP_FRAME_ISOLATED_SANDBOX);
  applyUIContext(url);
  url.searchParams.set('__multidex_app', appName);
  if (!target.resourceBase) url.searchParams.set('__multidex_cap', capability.token);
  if (options.reload) url.searchParams.set('__multidex_reload', options.reload);
  if (options.debug) url.searchParams.set('__multidex_debug', '1');
  for (const [key, previous] of liveFrameSessions) {
    if (previous.appName !== appName) continue;
    previous.renewController?.abort();
    liveFrameSessions.delete(key);
  }
  // The host orders mints; the window compares it with module_frame_taken.
  const minted = Number(capability.minted) || 0;
  liveFrameSessions.set(sessionKey(appName, capability.session), {
    appName,
    session: capability.session,
    frame: options.frame,
    origin: target.origin,
    resourceBase: target.resourceBase,
    onRetired: typeof options.onRetired === 'function' ? options.onRetired : null,
  });
  if (typeof options.onSession === 'function') options.onSession(capability.session, minted);
  return url.href;
}
