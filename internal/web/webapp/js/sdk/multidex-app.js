// MDX v1 application SDK. Injected by Multidex before application scripts.
(() => {
  'use strict';

  const launchURL = new URL(window.location.href);
  const launchName = launchURL.searchParams.get('__multidex_app');
  const launchToken = launchURL.searchParams.get('__multidex_cap');
  const injectedIdentity = window.__MULTIDEX_APP__;
  const identity = injectedIdentity || (
    /^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(launchName || '') && launchToken
      ? Object.freeze({name: launchName, token: launchToken})
      : null
  );
  if (!identity || !identity.name || !identity.token || window.mdx) return;
  let credential = identity.token;
  const tokenParts = credential.split('.');
  const frameSession = tokenParts.length === 6 && tokenParts[1] === 'frame' ? `${tokenParts[3]}.${tokenParts[4]}` : '';
  const shellURL = new URL(identity.shell_origin || launchURL);
  if (!identity.shell_origin) shellURL.hostname = '127.0.0.1';
  let alertTimer = 0;
  const pendingAlerts = new Map();
  const sendAlert = message => window.parent.postMessage({type:'multidex:frame:alert', app:identity.name,
    session:frameSession, ...message}, shellURL.origin);
  function flushAlerts() {
    alertTimer = 0;
    for (const [text, count] of pendingAlerts) if (count > 0) sendAlert({text, count});
    pendingAlerts.clear();
  }
  if (frameSession && window.parent !== window) {
    window.alert = function(message) {
      const text = arguments.length ? String(message) : '';
      if (pendingAlerts.has(text)) pendingAlerts.set(text, Math.min(Number.MAX_SAFE_INTEGER, pendingAlerts.get(text) + 1));
      else { pendingAlerts.set(text, 0); sendAlert({text, count:1}); }
      if (!alertTimer) alertTimer = setTimeout(flushAlerts, 1000);
    };
  }
  const resourceBase = identity.resource_base || '';
  // The same native-control defaults as the shell, without touching signed
  // package bytes or replacing an app's custom picker. Opaque frames must load
  // this read-only asset through their existing resource capability namespace.
  if (window.getComputedStyle && window.MutationObserver) {
    // A classic script in an opaque frame has about:blank as its import base.
    const controlsURL = new URL(`${resourceBase}/js/native-selects.js`, launchURL).href;
    void import(controlsURL).then(module => module.initNativeSelects()).catch(() => {});
  }
  if (resourceBase && launchURL.pathname.startsWith(resourceBase + '/')) {
    launchURL.pathname = launchURL.pathname.slice(resourceBase.length);
  }
  let lastActivity = Date.now(), renewTimer = 0, renewal = null, renewAfter = 0, credentialRejected = false;
  let recoveryAttempts = 0, renewalRetired = false;
  const agentWatches = new Set();
  const credentialExpiry = () => Number(credential.split('.')[2]) * 1000;
  const needsRenewal = () => frameSession && (credentialRejected || Date.now() >= credentialExpiry() - 60_000 || Date.now() - lastActivity >= 25 * 60_000);
  // Renewal starts before the credential lapses (the host drops an unexpired
  // one after 30 idle minutes). While it fails transiently, the current one
  // still authenticates, so requests keep using it instead of failing.
  const credentialUsable = () => !credentialRejected && Date.now() < credentialExpiry() && Date.now() - lastActivity < 30 * 60_000;
  const RENEWAL_RETRY_PAUSE_MS = 3_000;

  function scheduleRenewal() {
    clearTimeout(renewTimer);
    if (!frameSession || stopped) return;
    renewTimer = setTimeout(() => {
      // No idle heartbeat: an unused hidden document may expire. A subsequent
      // request or visibility change reauthenticates that same document.
      if (Date.now() - lastActivity < 25 * 60_000) void renewCredential();
    }, Math.max(30_000, credentialExpiry() - Date.now() - 60_000));
  }

  function renewCredential() {
    if (renewal) return renewal.promise;
    if (!frameSession || stopped || renewalRetired || Date.now() < renewAfter) return Promise.resolve(false);
    const id = `renew-${Date.now()}-${crypto.getRandomValues(new Uint32Array(2)).join('-')}`;
    let resolve;
    const promise = new Promise(done => { resolve = done; });
    const timer = setTimeout(() => finishRenewal(false), 6_000);
    renewal = {id,promise,resolve,timer};
    const message = {type:'multidex:frame:renew',id,app:identity.name,session:frameSession};
    if (resourceBase) {
      const channel = new MessageChannel();
      renewal.port = channel.port1;
      channel.port1.onmessage = event => receiveRenewal(event.data);
      window.parent.postMessage(message, shellURL.origin, [channel.port2]);
    } else {
      window.parent.postMessage(message, shellURL.origin);
    }
    return promise;
  }

  function finishRenewal(ok, token, retryable = true) {
    if (!renewal) return;
    const pending = renewal; renewal = null; clearTimeout(pending.timer);
    pending.port?.close();
    if (ok) { credential = token; credentialRejected = false; lastActivity = Date.now(); renewAfter = 0; recoveryAttempts = 0; scheduleRenewal(); }
    else {
      // A transient failure (a lost reply, a slow host) may be retried by the
      // next request after a short pause; renewal is idempotent on the host.
      renewAfter = Date.now() + (retryable ? RENEWAL_RETRY_PAUSE_MS : 30_000); clearTimeout(renewTimer);
      renewalRetired = !retryable;
      // Bounded recovery for already-active internal read channels. An unused
      // frame has no heartbeat; business requests are never replayed. A frame
      // that serves tools is different: while it is not ready the host refuses
      // its calls before dispatch, so it would never learn of them. After three
      // quick attempts it keeps retrying at a slow pace instead of going silent.
      if (retryable && !stopped && (handlers.size || ((eventHandlers.size || agentWatches.size) && recoveryAttempts < 3))) {
        const delay = recoveryAttempts < 3 ? [30_000,60_000,120_000][recoveryAttempts] : 300_000;
        recoveryAttempts++;
        renewTimer = setTimeout(() => { void renewCredential(); }, delay);
      }
    }
    pending.resolve(ok);
    if (ok && !stopped) {
      restartEventStream();
      if (handlers.size) void publishReady();
    }
  }

  window.addEventListener('message', event => {
    if (resourceBase || event.source !== window.parent || event.origin !== shellURL.origin) return;
    receiveRenewal(event.data);
  });
  function receiveRenewal(data) {
    if (!renewal || data?.type !== 'multidex:frame:renewed' || data.id !== renewal.id || data.app !== identity.name || data.session !== frameSession) return;
    const parts = typeof data.token === 'string' ? data.token.split('.') : [];
    if (!data.ok) { finishRenewal(false, undefined, data.retryable !== false); return; }
    if (parts.length !== 6 || parts[1] !== 'frame' || parts[0] !== identity.name || `${parts[3]}.${parts[4]}` !== frameSession ||
        Number(parts[2]) * 1000 <= Date.now() || Number(parts[2]) * 1000 < credentialExpiry()) return;
    finishRenewal(true, data.token);
  }
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && needsRenewal()) void renewCredential();
    if (document.visibilityState === 'visible') for (const watch of agentWatches) watch.refresh();
  });
  window.addEventListener('online', () => { for (const watch of agentWatches) watch.refresh(); });

  // The capability arrived in the shell-created navigation URL so native
  // frames can adopt the same contract. Remove it before the app's own scripts
  // run; Referrer-Policy: no-referrer on the response is the server-side guard
  // against subresource leakage if history replacement is unavailable.
  try {
    const clean = new URL(window.location.href);
    if (clean.searchParams.get('__multidex_cap') === identity.token) {
      clean.searchParams.delete('__multidex_cap');
      clean.searchParams.delete('__multidex_app');
      history.replaceState(history.state, '', `${clean.pathname}${clean.search}${clean.hash}`);
    }
  } catch (_) { /* opaque sandbox/history implementation */ }

  // Existing native/web modules commonly use fetch() for their own backend or
  // packaged data instead of mdx.request(). Preserve that behavior without an
  // ambient cookie: only same-host, caller-owned paths receive this frame's
  // capability, and the compiled backend re-derives the app from its MAC.
  const rawFetch = window.fetch.bind(window);
  const moduleRoot = `/modules/${identity.name}/`;
  const nativeRoot = `/v1/${identity.name}/`;
  const isScopedPath = pathname => pathname.startsWith(moduleRoot) || pathname.startsWith(nativeRoot) ||
    pathname === '/api/v1/self' || pathname.startsWith('/api/v1/self/') ||
    pathname.startsWith('/api/v1/bus/') || pathname.startsWith('/api/v1/providers/') ||
    pathname === '/api/v1/agent/instances' || pathname.startsWith('/api/v1/agent/instances/') ||
    pathname === '/api/v1/agent/catalog' || pathname.startsWith('/api/v1/agent/catalog/') ||
    pathname === '/api/v1/ui/languages' ||
    pathname === '/api/v1.0/self' || pathname.startsWith('/api/v1.0/self/') ||
    pathname.startsWith('/api/v1.0/bus/') || pathname.startsWith('/api/v1.0/providers/') ||
    pathname === '/api/v1.0/agent/instances' || pathname.startsWith('/api/v1.0/agent/instances/') ||
    pathname === '/api/v1.0/agent/catalog' || pathname.startsWith('/api/v1.0/agent/catalog/') ||
    pathname === '/api/v1.0/ui/languages' ||
    pathname === '/api/self' || pathname.startsWith('/api/self/') ||
    pathname.startsWith('/api/bus/') || pathname.startsWith('/v1/providers/');
  // Runtime-created package resources need the same cookie-free capability
  // URLs as the server-rewritten HTML/CSS. Patch only resource attributes on
  // concrete element types; external URLs and management routes stay untouched.
  function resourceURL(value) {
    try {
      const target = new URL(String(value), launchURL);
      if (target.origin !== launchURL.origin ||
          !(target.pathname.startsWith(moduleRoot) || target.pathname.startsWith(nativeRoot))) return value;
      target.pathname = resourceBase + target.pathname;
      return target.href;
    } catch (_) { return value; }
  }
  if (resourceBase && window.Element) {
    const attributes = {SCRIPT:['src'],LINK:['href'],IMG:['src'],SOURCE:['src'],VIDEO:['src','poster'],AUDIO:['src'],INPUT:['src'],A:['href']};
    const setAttribute = window.Element.prototype.setAttribute;
    window.Element.prototype.setAttribute = function(name, value) {
      if (attributes[this.tagName]?.includes(String(name).toLowerCase())) value = resourceURL(value);
      return setAttribute.call(this, name, value);
    };
    for (const [type, properties] of [['HTMLScriptElement',['src']],['HTMLLinkElement',['href']],['HTMLImageElement',['src']],['HTMLSourceElement',['src']],['HTMLVideoElement',['src','poster']],['HTMLAudioElement',['src']],['HTMLInputElement',['src']],['HTMLAnchorElement',['href']]]) {
      const prototype = window[type]?.prototype;
      if (!prototype) continue;
      for (const property of properties) {
        const descriptor = Object.getOwnPropertyDescriptor(prototype, property);
        if (!descriptor?.set || !descriptor.configurable) continue;
        Object.defineProperty(prototype, property, {...descriptor, set(value) { descriptor.set.call(this, resourceURL(value)); }});
      }
    }
  }
  window.fetch = async (input, options = {}) => {
    let target;
    try {
      target = new URL(input instanceof Request ? input.url : String(input), launchURL);
      if (resourceBase && target.origin === launchURL.origin && target.pathname.startsWith(resourceBase + '/')) {
        target.pathname = target.pathname.slice(resourceBase.length);
      }
    } catch (_) {
      return rawFetch(input, options);
    }
    if (target.origin !== launchURL.origin || !isScopedPath(target.pathname)) {
      return rawFetch(input, options);
    }
    if (needsRenewal() && !await renewCredential() && !credentialUsable()) throw new Error('Frame authentication is unavailable');
    const signal = options.signal || (input instanceof Request ? input.signal : undefined);
    if (signal?.aborted) throw new DOMException('Request was aborted', 'AbortError');
    const requestHeaders = input instanceof Request ? input.headers : undefined;
    const merged = new Headers(requestHeaders || undefined);
    new Headers(options.headers || undefined).forEach((value, name) => merged.set(name, value));
    merged.set('X-Multidex-App-Token', credential);
    lastActivity = Date.now();
    if (resourceBase) {
      if (input instanceof Request) {
        // Rebuild on the scoped URL without losing the body or duplicating a
        // streaming upload. Chromium requires duplex for a ReadableStream.
        const request = new Request(input, options);
        input = new Request(target.href, {
          method: request.method, headers: merged, body: request.body, signal: request.signal,
          ...(request.body ? {duplex: 'half'} : {}), credentials: 'omit', redirect: request.redirect,
          cache: request.cache, mode: request.mode, referrerPolicy: request.referrerPolicy,
          integrity: request.integrity,
        });
        options = {};
      } else input = target.href;
    }
    const response = await rawFetch(input, {...options, headers: merged, credentials: 'omit'});
    if (response.status === 401 && (!target.pathname.startsWith(nativeRoot) && !target.pathname.startsWith(moduleRoot) ||
        response.headers?.get('X-Multidex-Frame-Rejected') === '1')) { credentialRejected = true; void renewCredential(); }
    return response; // An application request is never replayed after auth failure.
  };

  // Axios and older modules commonly use XMLHttpRequest rather than fetch.
  // Apply the identical same-origin/path predicate at open time and attach the
  // capability only to matching requests at send time.
  const scopedXHR = new WeakSet();
  const observedXHR = new WeakSet();
  const xhrRequests = new WeakMap();
  const rawXHROpen = XMLHttpRequest.prototype.open;
  const rawXHRSend = XMLHttpRequest.prototype.send;
  const rawXHRAbort = XMLHttpRequest.prototype.abort;
  XMLHttpRequest.prototype.open = function(method, url, ...rest) {
    xhrRequests.set(this, {async:rest[0] !== false, sent:false});
    scopedXHR.delete(this);
    try {
      const target = new URL(String(url), launchURL);
      if (resourceBase && target.origin === launchURL.origin && target.pathname.startsWith(resourceBase + '/')) {
        target.pathname = target.pathname.slice(resourceBase.length);
      }
      if (target.origin === launchURL.origin && isScopedPath(target.pathname)) {
        scopedXHR.add(this);
        xhrRequests.get(this).moduleBackend = target.pathname.startsWith(nativeRoot) || target.pathname.startsWith(moduleRoot);
        if (resourceBase) url = target.href;
      }
    } catch (_) { /* XMLHttpRequest reports its own malformed URL error */ }
    if (!observedXHR.has(this) && this.addEventListener) {
      observedXHR.add(this);
      this.addEventListener('loadend', () => {
        if (scopedXHR.has(this) && this.status === 401 && (!xhrRequests.get(this)?.moduleBackend || this.getResponseHeader?.('X-Multidex-Frame-Rejected') === '1')) { credentialRejected = true; void renewCredential(); }
      });
    }
    return rawXHROpen.call(this, method, url, ...rest);
  };
  XMLHttpRequest.prototype.abort = function() {
    xhrRequests.delete(this);
    return rawXHRAbort.call(this);
  };
  XMLHttpRequest.prototype.send = function(body) {
    if (!scopedXHR.has(this)) return rawXHRSend.call(this,body);
    const pending = xhrRequests.get(this);
    if (pending?.sent) throw new DOMException('Request was already sent','InvalidStateError');
    if (pending) pending.sent = true;
    const send = () => {
      try { this.setRequestHeader('X-Multidex-App-Token', credential); } catch (_) {}
      lastActivity = Date.now();
      return rawXHRSend.call(this,body);
    };
    if (pending?.async && needsRenewal()) {
      const fail = () => {
        xhrRequests.delete(this);
        rawXHRAbort.call(this);
        this.dispatchEvent(new ProgressEvent('error'));
        this.dispatchEvent(new ProgressEvent('loadend'));
      };
      void renewCredential().then(ok => {
        if (stopped || xhrRequests.get(this) !== pending) return;
        if (ok || credentialUsable()) {
          try { send(); } catch (_) { fail(); }
        } else fail();
      });
      return;
    }
    // A synchronous XHR cannot wait for parent postMessage without blocking
    // its response. Keep its synchronous result; reauthenticate only future work.
    if (needsRenewal()) void renewCredential();
    return send();
  };

  const handlers = new Map();
  let cursor = 0;
  let stopped = false;
  let polling = false;
  const pendingCompletions = new Map();
  let readyQueued = false, readyInFlight = false, readyDirty = false;

  const headers = (json = false) => {
    const value = {'X-Multidex-App-Token': credential};
    if (json) value['Content-Type'] = 'application/json';
    return value;
  };

  async function request(path, {responseType = 'json', ...options} = {}) {
    const multipart = typeof FormData !== 'undefined' && options.body instanceof FormData;
    const response = await fetch(path, {
      ...options,
      headers: {...headers(options.body !== undefined && !multipart), ...(options.headers || {})},
      credentials: 'same-origin',
    });
    if (response.ok && responseType === 'blob') return response.blob();
    if (response.status === 204) return {};
    const payload = response.ok ? await response.json() : await response.json().catch(() => ({}));
    if (!response.ok) {
      return {ok: false, error: {code: 'transport_error', message: payload.error || `HTTP ${response.status}`, retryable: response.status >= 500}, transport_status: response.status};
    }
    return payload;
  }

  // ---- UI context (theme + language contract v1) ---------------------------
  // This script is a blocking <head> prelude, so applying the src query
  // parameters here happens before the document's first paint.

  const CONTEXT_TYPE = 'multidex:ui:context';
  const THEMES = new Set(['quardex', 'dark', 'light']);
  const LANG_RE = /^[a-z]{2}$/;
  const contextListeners = new Set();
  const context = {theme: null, lang: null};

  function applyContext(theme, lang) {
    let changed = false;
    if (THEMES.has(theme) && theme !== context.theme) {
      context.theme = theme;
      document.documentElement.dataset.mdxTheme = theme;
      changed = true;
    }
    if (typeof lang === 'string' && LANG_RE.test(lang) && lang !== context.lang) {
      context.lang = lang;
      document.documentElement.lang = lang;
      changed = true;
    }
    return changed;
  }

  {
    const params = new URLSearchParams(window.location.search);
    applyContext(params.get('__multidex_theme'), params.get('__multidex_lang'));
  }

  window.addEventListener('message', (event) => {
    // frame-ancestors 'self' admits the real shell, while an opaque nested app
    // serializes its origin as "null" and cannot impersonate that shell.
    if (event.source !== window.parent || event.origin === 'null') return;
    const data = event.data;
    if (!data || typeof data !== 'object' || data.type !== CONTEXT_TYPE || data.v !== 1) return;
    if (applyContext(data.theme, data.lang)) {
      const snapshot = Object.freeze({theme: context.theme, lang: context.lang});
      contextListeners.forEach((listener) => {
        try { listener(snapshot); } catch (_) { /* the listener's own problem */ }
      });
    }
    if (data.repaint) reportRepaint(event.source, event.origin, data.repaint);
  });

  // After a switch the shell renders a hidden module once and waits for this
  // answer. Nobody sees the frame yet, so colour transitions jump to their end.
  function reportRepaint(shell, origin, id) {
    window.requestAnimationFrame(() => {
      for (const animation of document.getAnimations?.() || []) {
        if (window.CSSTransition && animation instanceof window.CSSTransition) {
          try { animation.finish(); } catch (_) { /* already over */ }
        }
      }
      window.requestAnimationFrame(() => shell.postMessage({type: 'multidex:ui:repainted', id}, origin));
    });
  }

  // ---- Application events (notification grade, delivery best-effort) -------
  // One fetch-streamed SSE connection to /api/v1/bus/stream carries every
  // subscribed pattern; EventSource cannot send the token header, fetch can.

  const EVENT_PATTERN_RE = /^(\*|[a-z0-9][a-z0-9-]{0,63}\.(\*|[a-z0-9_]{1,32}))$/;
  const eventHandlers = new Map(); // pattern -> Set of handlers
  let streamGeneration = 0;
  let streamAbort = null;

  function matchesPattern(pattern, from, event) {
    if (pattern === '*') return true;
    const dot = pattern.lastIndexOf('.');
    const app = pattern.slice(0, dot);
    const name = pattern.slice(dot + 1);
    return app === from && (name === '*' || name === event);
  }

  function dispatchBusEvent(message) {
    if (!message || typeof message !== 'object') return;
    eventHandlers.forEach((set, pattern) => {
      if (!matchesPattern(pattern, message.from, message.event)) return;
      set.forEach((handler) => {
        try { handler(message); } catch (_) { /* the handler's own problem */ }
      });
    });
  }

  function dispatchFrame(frame) {
    let name = 'message';
    const data = [];
    for (const line of frame.split('\n')) {
      if (line.startsWith(':')) continue;
      if (line.startsWith('event:')) name = line.slice(6).trim();
      else if (line.startsWith('data:')) data.push(line.slice(5).replace(/^ /, ''));
    }
    if (name !== 'bus_event' || !data.length) return;
    try { dispatchBusEvent(JSON.parse(data.join('\n'))); } catch (_) { /* partial frame */ }
  }

  async function runEventStream(generation) {
    while (!stopped && eventHandlers.size && generation === streamGeneration) {
      const controller = new AbortController();
      streamAbort = controller;
      try {
        const patterns = [...eventHandlers.keys()].sort().join(',');
        const response = await fetch(`/api/v1/bus/stream?events=${encodeURIComponent(patterns)}`, {
          headers: headers(), credentials: 'same-origin', signal: controller.signal,
        });
        if (!response.ok || !response.body) throw new Error(`HTTP ${response.status}`);
        const reader = response.body.getReader();
        const decoder = new TextDecoder();
        let buffer = '';
        for (;;) {
          const {done, value} = await reader.read();
          if (done) break;
          buffer += decoder.decode(value, {stream: true});
          let cut;
          while ((cut = buffer.indexOf('\n\n')) >= 0) {
            dispatchFrame(buffer.slice(0, cut));
            buffer = buffer.slice(cut + 2);
          }
        }
      } catch (_) { /* disconnected; retry below */ }
      if (stopped || !eventHandlers.size || generation !== streamGeneration) return;
      if (credentialRejected && !await renewCredential()) return;
      await new Promise(resolve => setTimeout(resolve, 1000));
    }
  }

  function restartEventStream() {
    streamGeneration++;
    if (streamAbort) { streamAbort.abort(); streamAbort = null; }
    if (!stopped && eventHandlers.size) void runEventStream(streamGeneration);
  }

  // ---- Tool inbox ----------------------------------------------------------

  function publishReady() {
    readyDirty = true;
    if (readyQueued || readyInFlight || stopped) return;
    readyQueued = true;
    queueMicrotask(() => { void flushReady(); });
  }

  async function flushReady() {
    readyQueued = false;
    if (readyInFlight || stopped) return;
    readyInFlight = true;
    try {
      while (readyDirty && !stopped) {
        readyDirty = false;
        let result;
        try {
          result = await request('/api/v1/bus/ready', {
            method: 'POST',
            body: JSON.stringify({tools: [...handlers.keys()].sort()}),
          });
        } catch (_) { return; }
        if (result.ok === false || stopped) return;
        if (!polling) {
          polling = true;
          void poll();
        }
      }
    } finally {
      readyInFlight = false;
      if (readyDirty && !stopped && !readyQueued) {
        readyQueued = true;
        queueMicrotask(() => { void flushReady(); });
      }
    }
  }

  // The host asks the shell to reconcile a running module before every call
  // to a frame tool, and the shell passes that on here. A hidden frame whose
  // credential lapsed or whose inbox loop stopped would otherwise never see
  // the calls the host refuses meanwhile: re-authenticate, announce the tools
  // again and resume the inbox. A healthy frame (polling with a fresh
  // credential) has nothing to repair and sends nothing.
  let lastWakeReady = 0;
  window.addEventListener('message', event => {
    if (event.source !== window.parent || event.origin !== shellURL.origin || event.data?.type !== 'multidex:frame:wake') return;
    if (stopped || !handlers.size || (polling && !needsRenewal()) || Date.now() - lastWakeReady < 10_000) return;
    lastWakeReady = Date.now();
    void publishReady();
  });

  async function complete(item, body) {
    const result = await request(`/api/v1/bus/results/${encodeURIComponent(item.request_id)}`, {
      method: 'POST',
      body,
    });
    const status = result.transport_status || 0;
    return {
      ok: result.ok !== false || status === 404,
      status,
      error: result.error?.message || '',
    };
  }

  async function deliverCompletion(item, entry) {
    let res = await complete(item, entry.body);
    if (res.ok) {
      pendingCompletions.delete(item.request_id);
      return true;
    }
    if (res.status >= 400 && res.status < 500 && res.status !== 401 && res.status !== 404 && !entry.replaced4xx) {
      entry.replaced4xx = true;
      const code = res.status === 413 || res.status === 400 ? 'result_too_large' : 'tool_error';
      entry.body = JSON.stringify({ok: false, error: {code, message: String(res.error || 'Tool result rejected by host').slice(0, 512)}});
      res = await complete(item, entry.body);
      if (res.ok) {
        pendingCompletions.delete(item.request_id);
        return true;
      }
    }
    return false;
  }

  async function invoke(item) {
    const id = item.request_id;
    const saved = pendingCompletions.get(id);
    if (saved) {
      return deliverCompletion(item, saved);
    }
    const payload = item.envelope && item.envelope.payload;
    const handler = payload && handlers.get(payload.tool);
    if (!handler) {
      const res = await complete(item, JSON.stringify({ok: false, error: {code: 'tool_error', message: `Handler ${payload && payload.tool} is not registered`}}));
      return res.ok;
    }
    let response;
    try {
      const result = await handler(payload.args || {}, payload.meta || {});
      response = {ok: true, result};
    } catch (error) {
      const code = typeof error?.code === 'string' && /^[a-z][a-z0-9_]{0,63}$/.test(error.code) ? error.code : 'tool_error';
      response = {ok: false, error: {code, message: String(error && error.message || error).slice(0, 512)}};
    }
    let body;
    try { body = JSON.stringify(response); }
    catch (_) { body = JSON.stringify({ok:false,error:{code:'tool_error',message:'Handler result is not JSON serializable'}}); }
    const entry = {body, replaced4xx: false};
    pendingCompletions.set(id, entry);
    return deliverCompletion(item, entry);
  }

  // PollSession lets a holder advance past its claims. Keep the result
  // locally until acknowledgement, independently of subsequent long polls.
  // Calls of the same tool retain order, while status/cancel can run now.
  const running = new Set(), byTool = new Map();
  function dispatch(item) {
    const id = item.request_id, tool = item.envelope?.payload?.tool;
    if (running.has(id)) return;
    running.add(id);
    const run = async () => {
      if (stopped || renewalRetired) return;
      let attempts = 0;
      while (!stopped && !renewalRetired) {
        try {
          if (await invoke(item)) return;
        } catch {
          // Only the saved bytes can be retried after an ambiguous write.
          if (!pendingCompletions.has(id)) return;
        }
        if (++attempts > 1) await new Promise(resolve => setTimeout(resolve, Math.min(5000, attempts * 250)));
      }
    };
    const job = (byTool.get(tool) || Promise.resolve()).then(run).finally(() => {
      running.delete(id);
      pendingCompletions.delete(id);
      if (byTool.get(tool) === job) byTool.delete(tool);
    });
    byTool.set(tool, job);
  }

  async function poll() {
    while (!stopped) {
      try {
        const payload = await request(`/api/v1/bus/inbox?wait=25s&since=${cursor}`);
        if (payload.ok === false) {
          if (payload.transport_status === 401 && !await renewCredential()) break;
          await new Promise(resolve => setTimeout(resolve, 1000));
          continue;
        }
        if (stopped || renewalRetired) break;
        for (const item of payload.items || []) dispatch(item);
        cursor = Math.max(cursor, Number(payload.cursor || 0));
      } catch {
        if (needsRenewal() && !await renewCredential() && !credentialUsable()) break;
        await new Promise(resolve => setTimeout(resolve, 1000));
      }
    }
    polling = false;
  }

  const instancePath = id => `/api/v1/agent/instances/${encodeURIComponent(id)}`;
  const queryPath = (path, values) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(values)) if (value !== undefined && value !== null) query.set(key, value);
    return path + (query.size ? `?${query}` : '');
  };

  // Compatibility reads for an already saved native snapshot. Connections
  // without native.import.snapshot_id have no archive to read. Exhausting a cursor does
  // not upgrade partial/unknown source coverage to a complete archive.
  async function* nativeHistoryPages(id, {view = 'archive', cursor, limit, signal} = {}) {
    const seen = new Set(); let snapshot = '';
    while (true) {
      if (signal?.aborted) throw signal.reason || new DOMException('Aborted', 'AbortError');
      const token = cursor || '';
      if (seen.has(token)) throw new Error('Native history cursor did not advance');
      seen.add(token);
      const page = await request(queryPath(instancePath(id) + '/native/history', {view, cursor, limit}), {signal});
      if (page?.ok === false) throw page;
      if (!page?.snapshot?.id || page.snapshot.view !== view || !Array.isArray(page.items) ||
          page.session_id && page.session_id !== id || page.next_cursor != null && typeof page.next_cursor !== 'string') {
        throw new Error('Native history page identity is invalid');
      }
      const identity = JSON.stringify([page.snapshot.id, page.snapshot.revision, page.snapshot.view]);
      if (snapshot && snapshot !== identity) throw new Error('Native history snapshot changed');
      if (page.next_cursor && seen.has(page.next_cursor)) throw new Error('Native history cursor did not advance');
      snapshot = identity;
      yield page;
      cursor = page.next_cursor;
      if (!cursor) return;
    }
  }

  // Snapshots, including live output and queue/question state, remain the sole
  // authority. Poll only reads, never replay a message or merge a partial event.
  function watchAgent(id, onSnapshot, {intervalMs = 1500, limit = 40, onError = () => {}, signal} = {}) {
    if (typeof id !== 'string' || !id || typeof onSnapshot !== 'function' || typeof onError !== 'function') throw new TypeError('mdx.agents.watch requires an instance ID and callbacks');
    if (!Number.isInteger(intervalMs) || intervalMs < 250 || intervalMs > 60000 || !Number.isInteger(limit) || limit < 0 || limit > 200) throw new TypeError('Invalid agent watch interval or snapshot limit');
    let disposed = false, timer = 0, requestTimer = 0, pending = null, refreshPending = false, failures = 0;
    const report = error => { try { onError(error); } catch (_) { /* A callback must not strand the read channel. */ } };
    const dispose = () => {
      if (disposed) return;
      disposed = true; clearTimeout(timer); timer = 0;
      clearTimeout(requestTimer); requestTimer = 0;
      pending?.abort(); agentWatches.delete(watch);
      signal?.removeEventListener('abort', dispose);
    };
    const refresh = () => {
      if (disposed || stopped) return;
      clearTimeout(timer); timer = 0;
      if (pending) { refreshPending = true; return; }
      void poll();
    };
    const watch = {dispose, refresh};
    async function poll() {
      if (disposed || stopped) return;
      const controller = new AbortController(); pending = controller;
      requestTimer = setTimeout(() => controller.abort(), 30000);
      try {
        const snapshot = await request(queryPath(instancePath(id), {limit}), {signal: controller.signal});
        if (disposed || stopped) return;
        if (snapshot?.ok === false) throw snapshot;
        if (snapshot?.id !== id || !Number.isSafeInteger(snapshot.revision) || snapshot.revision < 0) throw new Error('Agent snapshot identity or revision is invalid');
        failures = 0;
        try { onSnapshot(snapshot); } catch (error) { report(error); }
      } catch (error) {
        if (disposed || stopped) return;
        failures++;
        report(error);
        const status = error?.transport_status;
        if (status === 403 || status === 404 || status === 401 && (!frameSession || renewalRetired) || renewalRetired) dispose();
      } finally {
        clearTimeout(requestTimer); requestTimer = 0; pending = null;
        if (!disposed && !stopped) {
          const delay = Math.max(refreshPending ? 0 : Math.min(60000, intervalMs * 2 ** Math.min(failures, 4)), renewAfter - Date.now());
          refreshPending = false; timer = setTimeout(refresh, delay);
        }
      }
    }
    // The return value is both the conventional unsubscribe function and an
    // explicit disposable handle, with refresh for application-driven reloads.
    Object.assign(dispose, {dispose, refresh});
    if (!stopped && !signal?.aborted) {
      agentWatches.add(watch); signal?.addEventListener('abort', dispose, {once: true}); refresh();
    } else dispose();
    return dispose;
  }
  // The host places a small grip over registered source elements. Native
  // pointer events stay in the shell: opaque iframe permissions stay intact.
  const dragTargets = new Map(), dragSources = new Map(), dragDisposers = new Set(), receivedDrops = new Set();
  let dragGeneration = '';
  const dragType = /^[a-z0-9][a-z0-9!#$&^_.+-]{0,63}\/[a-z0-9][a-z0-9!#$&^_.+-]{0,95}$/;
  const dragID = () => [...crypto.getRandomValues(new Uint8Array(16))].map(value => value.toString(16).padStart(2, '0')).join('');
  const sendDrag = value => window.parent.postMessage({type: 'multidex:drag:frame', session: frameSession, generation: dragGeneration, ...value}, shellURL.origin);
  function publishDragTargets() {
    if (stopped || !frameSession || !dragGeneration) return;
    const geometry = entry => {
      if (!entry.element.isConnected) return null;
      const style = window.getComputedStyle?.(entry.element);
      if (style?.visibility === 'hidden' || style?.display === 'none') return null;
      const box = entry.element.getBoundingClientRect();
      let left = Math.max(0, box.left), top = Math.max(0, box.top);
      let right = Math.min(window.innerWidth ?? Infinity, box.left + box.width), bottom = Math.min(window.innerHeight ?? Infinity, box.top + box.height);
      for (let parent = entry.element.parentElement; parent; parent = parent.parentElement) {
        const css = window.getComputedStyle?.(parent), rect = parent.getBoundingClientRect();
        if (css && /^(auto|scroll|hidden|clip)$/.test(css.overflowX)) {
          left = Math.max(left, rect.left + parent.clientLeft); right = Math.min(right, rect.left + parent.clientLeft + parent.clientWidth);
        }
        if (css && /^(auto|scroll|hidden|clip)$/.test(css.overflowY)) {
          top = Math.max(top, rect.top + parent.clientTop); bottom = Math.min(bottom, rect.top + parent.clientTop + parent.clientHeight);
        }
      }
      return right > left && bottom > top ? {x: left, y: top, width: right - left, height: bottom - top} : null;
    };
    const targets = [], sources = [];
    for (const [id, entry] of dragTargets) { const box = geometry(entry); if (box) targets.push({id, types: entry.types, ...box}); }
    for (const [id, entry] of dragSources) { const box = geometry(entry); if (box) sources.push({id, type: entry.type, label: entry.label, ...box}); }
    sendDrag({action: 'register', targets, sources});
  }
  const dragResize = typeof ResizeObserver === 'function' ? new ResizeObserver(publishDragTargets) : null;
  window.addEventListener('resize', publishDragTargets);
  window.addEventListener('scroll', publishDragTargets, true);
  window.addEventListener('message', event => {
    const data = event.data;
    if (event.source !== window.parent || event.origin !== shellURL.origin || data?.type !== 'multidex:drag:host' || data.session !== frameSession || stopped) return;
    if (data.action === 'refresh') {
      if (!/^[a-f0-9]{32}$/.test(data.generation)) return;
      dragGeneration = data.generation; publishDragTargets(); return;
    }
    if (data.generation !== dragGeneration) return;
    if (data.action === 'prepare' && /^[a-f0-9]{32}$/.test(data.id)) {
      const entry = dragSources.get(data.source);
      if (!entry || !entry.element.isConnected) return;
      try {
        const selected = entry.getData ? entry.getData() : entry.data;
        if (selected && typeof selected.then === 'function') throw new TypeError('getData must return JSON synchronously');
        const text = JSON.stringify(selected);
        if (typeof text !== 'string' || new TextEncoder().encode(text).length > 65536) throw new TypeError('Transfer exceeds 64 KiB');
        sendDrag({action: 'prepared', id: data.id, source: data.source, ok: true, data: JSON.parse(text)});
      } catch (_) { sendDrag({action: 'prepared', id: data.id, source: data.source, ok: false}); }
      return;
    }
    if (data.action !== 'drop' || !/^[a-f0-9]{32}$/.test(data.id) || receivedDrops.has(data.id)) return;
    const entry = dragTargets.get(data.target);
    if (!entry || !entry.element.isConnected || !entry.types.includes(data.format)) return;
    receivedDrops.add(data.id);
    if (receivedDrops.size > 128) receivedDrops.delete(receivedDrops.values().next().value);
    entry.onDrop(Object.freeze({id: data.id, from: data.from, type: data.format, data: data.data}));
  });
  function observeDragElement(element, entries, id, entry) {
    entries.set(id, entry); dragResize?.observe(element); publishDragTargets();
    const dispose = () => {
      if (!entries.delete(id)) return;
      if (![...dragTargets.values(), ...dragSources.values()].some(item => item.element === element)) dragResize?.unobserve(element);
      dragDisposers.delete(dispose); publishDragTargets();
    };
    dragDisposers.add(dispose); return dispose;
  }
  const dragDrop = Object.freeze({
    draggable(element, {type, data, getData, label = ''} = {}) {
      if (!frameSession || !(element instanceof Element) || typeof type !== 'string' || !dragType.test(type) || getData != null && typeof getData !== 'function') throw new TypeError('draggable requires an element, MIME type and optional getData function');
      if (dragSources.size >= 64) throw new RangeError('At most 64 drag sources per frame');
      return observeDragElement(element, dragSources, dragID(), {element, type, data, getData, label: String(label).slice(0, 80)});
    },
    dropTarget(element, {types, onDrop} = {}) {
      if (!frameSession || !(element instanceof Element) || !Array.isArray(types) || !types.length || types.length > 16 || !types.every(type => typeof type === 'string' && dragType.test(type)) || typeof onDrop !== 'function') throw new TypeError('dropTarget requires an element, MIME types and onDrop');
      if (dragTargets.size >= 64) throw new RangeError('At most 64 drop targets per frame');
      return observeDragElement(element, dragTargets, dragID(), {element, types: [...new Set(types)], onDrop});
    },
    refresh: publishDragTargets,
  });

  const mdx = {
    app: identity.name,
    version: '1',
    dragDrop,

    get context() { return Object.freeze({theme: context.theme, lang: context.lang}); },
    get theme() { return context.theme; },
    get lang() { return context.lang; },

    // The server knows this build's catalog; only this frame knows its current
    // UI language. Read context after the request so an in-flight change wins.
    async languages({signal} = {}) {
      const catalog = await request('/api/v1/ui/languages', {signal});
      return {...catalog, current_locale: context.lang};
    },

    onContextChange(callback) {
      if (typeof callback !== 'function') {
        throw new TypeError('mdx.onContextChange requires a function');
      }
      contextListeners.add(callback);
      return () => { contextListeners.delete(callback); };
    },

    registerTool(name, handler) {
      if (!/^[a-z0-9_]{1,32}$/.test(name) || typeof handler !== 'function') {
        throw new TypeError('mdx.registerTool requires a valid name and function');
      }
      handlers.set(name, handler);
      void publishReady();
      return () => {
        handlers.delete(name);
        void publishReady();
      };
    },

    call(to, tool, args = {}, options = {}) {
      const meta = {...(options.meta || {})};
      if (!meta.dedup_key) {
        meta.dedup_key = `${identity.name}-${Date.now()}-${crypto.getRandomValues(new Uint32Array(2)).join('-')}`;
      }
      if (options.plan_id) meta.plan_id = options.plan_id;
      if (options.dry_run) meta.dry_run = true;
      return request('/api/v1/bus/call', {
        method: 'POST',
        body: JSON.stringify({to, tool, args, timeout_ms: options.timeout_ms, meta}),
      });
    },

    emit(event, payload) {
      return request('/api/v1/bus/emit', {
        method: 'POST',
        body: JSON.stringify({event, payload}),
      });
    },

    // Subscribe to application events: '*', '<app>.*' or '<app>.<event>'.
    // The handler receives {seq, at, from, event, payload}. Delivery is
    // best-effort notification — state you must not miss belongs in a tool
    // call, not an event.
    on(pattern, handler) {
      if (!EVENT_PATTERN_RE.test(pattern) || typeof handler !== 'function') {
        throw new TypeError('mdx.on requires a pattern (*, app.*, app.event) and a function');
      }
      let set = eventHandlers.get(pattern);
      const isNewPattern = !set;
      if (!set) {
        set = new Set();
        eventHandlers.set(pattern, set);
      }
      set.add(handler);
      if (isNewPattern) restartEventStream();
      return () => {
        const registered = eventHandlers.get(pattern);
        if (!registered || !registered.delete(handler)) return;
        if (!registered.size) {
          eventHandlers.delete(pattern);
          restartEventStream();
        }
      };
    },

    registry() {
      return request('/api/v1/bus/registry');
    },

    providers() {
      return this.call('providers', 'list', {});
    },

    currentProvider() {
      return this.call('providers', 'current', {});
    },

    runAgent({provider, model = '', instruction, input, timeout_seconds}, options = {}) {
      return this.call('providers', 'agent', {provider, model, instruction, input, timeout_seconds}, options);
    },

    // Startup restores the same named context. Sending is explicit and uses a
    // caller-persisted request_id so a lost response can be resolved safely.
    agents: Object.freeze({
      providers() { return request('/api/v1/agent/catalog'); },
      models(provider, {model = '', signal} = {}) {
        return request(queryPath(`/api/v1/agent/catalog/${encodeURIComponent(provider)}/models`, {model}), {signal});
      },
      supportsTaskInstructions: true,
      ensure(spec) { return request('/api/v1/agent/instances', {method: 'POST', body: JSON.stringify(spec)}); },
      list({signal} = {}) { return request('/api/v1/agent/instances', {signal}); },
      history({limit, signal} = {}) { return request(queryPath('/api/v1/agent/instances/history', {limit}), {signal}); },
      get(id, {before, limit, signal} = {}) { return request(queryPath(instancePath(id), {before, limit}), {signal}); },
      nativeSessions({cursor, limit, signal} = {}) { return request(queryPath('/api/v1/agent/instances/native-sessions', {cursor, limit}), {signal}); },
      // Connect the exact native session without copying its earlier messages
      // or generating. Subsequent local history is available through get().
      resume(input, {signal} = {}) {
        if (typeof input?.request_id !== 'string' || !input.request_id || typeof input?.source_ref !== 'string' || !input.source_ref) throw new TypeError('mdx.agents.resume requires a stable request_id and source_ref');
        return request('/api/v1/agent/instances/import', {method: 'POST', body: JSON.stringify(input), signal});
      },
      // Legacy saved archives only; these methods never read provider storage.
      nativeHistory(id, {view = 'archive', cursor, limit, signal} = {}) { return request(queryPath(instancePath(id) + '/native/history', {view, cursor, limit}), {signal}); },
      nativeHistoryText(id, {ref, offset = 0, limit = 2048, signal} = {}) { return request(queryPath(instancePath(id) + '/native/history/text', {ref, offset, limit}), {signal}); },
      nativeHistoryPages,
      // Retained endpoint compatibility; a ready connection has no copy job.
      cancelImport(id) { return request(instancePath(id) + '/native-import/cancel', {method: 'POST', body: '{}'}); },
      delete(id) { return request(instancePath(id), {method: 'DELETE'}); },
      watch: watchAgent,
      send(id, message) {
        if (typeof message?.request_id !== 'string' || !message.request_id) throw new TypeError('mdx.agents.send requires a stable request_id');
        return request(instancePath(id) + '/messages', {method: 'POST', body: JSON.stringify(message)});
      },
      request(id, requestID) { return request(instancePath(id) + `/requests/${encodeURIComponent(requestID)}`); },
      stop(id, turnID) { return request(instancePath(id) + `/turns/${encodeURIComponent(turnID)}/stop`, {method: 'POST', body: '{}'}); },
      route(id) { return request(instancePath(id) + '/route'); },
      setRoute(id, route) { return request(instancePath(id) + '/route', {method: 'PUT', body: JSON.stringify(route)}); },
      quotaSettings(id) { return request(instancePath(id) + '/quota-settings'); },
      setQuotaSettings(id, settings) { return request(instancePath(id) + '/quota-settings', {method: 'PUT', body: JSON.stringify(settings)}); },
      text(id, turnID, {field = 'output', offset = 0, limit = 4096} = {}) {
        return request(queryPath(instancePath(id) + `/turns/${encodeURIComponent(turnID)}/text`, {field, offset, limit}));
      },
      calls(id, {after, limit} = {}) { return request(queryPath(instancePath(id) + '/calls', {after, limit})); },
      call(id, callID) { return request(instancePath(id) + `/calls/${encodeURIComponent(callID)}`); },
      callText(id, callID, {field, seq, bytes, offset = 0, limit = 2048} = {}) {
        return request(queryPath(instancePath(id) + `/calls/${encodeURIComponent(callID)}/text`, {field, seq, bytes, offset, limit}));
      },
      callSearch(id, callID, {field, q, seq, bytes, cursor, limit, scan_bytes} = {}) {
        return request(queryPath(instancePath(id) + `/calls/${encodeURIComponent(callID)}/search`, {field, q, seq, bytes, cursor, limit, scan_bytes}));
      },
      historySearch(id, {q, turn, cursor, limit} = {}) { return request(queryPath(instancePath(id) + '/history/search', {q, turn, cursor, limit})); },
      historyRead(id, {ref, turn, offset = 0, limit = 2048} = {}) { return request(queryPath(instancePath(id) + '/history/read', {ref, turn, offset, limit})); },
      jobs(id) { return request(instancePath(id) + '/jobs'); },
      job(id, jobID) { return request(instancePath(id) + `/jobs/${encodeURIComponent(jobID)}`); },
      context(id) { return request(instancePath(id) + '/context'); },
      memory(id) { return request(instancePath(id) + '/memory'); },
      setMemoryRoute(id, route) { return request(instancePath(id) + '/memory/route', {method: 'PUT', body: JSON.stringify(route)}); },
      recordMemory(id, input) {
        if (typeof input?.request_id !== 'string' || !input.request_id || typeof input?.content !== 'string' || !input.content.trim()) throw new TypeError('mdx.agents.recordMemory requires a stable request_id and nonempty content');
        return request(instancePath(id) + '/memory/record', {method: 'POST', body: JSON.stringify(input)});
      },
      memoryOperation(id, operationID) { return request(instancePath(id) + `/memory/operations/${encodeURIComponent(operationID)}`); },
      cancelMemory(id, operationID) { return request(instancePath(id) + `/memory/operations/${encodeURIComponent(operationID)}/cancel`, {method: 'POST', body: '{}'}); },
      files(id) { return request(instancePath(id) + '/files'); },
      attach(id, file, name = file?.name) {
        if (!name) throw new TypeError('mdx.agents.attach requires a filename');
        const form = new FormData(); form.append('file', file, name);
        return request(instancePath(id) + '/files', {method: 'POST', body: form});
      },
      readFile(id, fileID, {offset = 0, limit = 4096} = {}) {
        const query = new URLSearchParams({offset, limit});
        return request(instancePath(id) + `/files/${encodeURIComponent(fileID)}/read?${query}`);
      },
      downloadFile(id, fileID) { return request(instancePath(id) + `/files/${encodeURIComponent(fileID)}/content`, {responseType: 'blob'}); },
      schedules(id) { return request(instancePath(id) + '/schedules'); },
      createSchedule(id, spec) { return request(instancePath(id) + '/schedules', {method: 'POST', body: JSON.stringify(spec)}); },
      updateSchedule(id, scheduleID, patch) { return request(instancePath(id) + `/schedules/${encodeURIComponent(scheduleID)}`, {method: 'PUT', body: JSON.stringify(patch)}); },
      removeSchedule(id, scheduleID) { return request(instancePath(id) + `/schedules/${encodeURIComponent(scheduleID)}`, {method: 'DELETE'}); },
      queue(id) { return request(instancePath(id) + '/queue'); },
      enqueue(id, input) {
        if (!input?.request_id) throw new TypeError('mdx.agents.enqueue requires a stable request_id');
        return request(instancePath(id) + '/queue', {method: 'POST', body: JSON.stringify(input)});
      },
      cancelQueued(id, requestID) { return request(instancePath(id) + `/queue/${encodeURIComponent(requestID)}`, {method: 'DELETE'}); },
      steerQueued(id, requestID) { return request(instancePath(id) + `/queue/${encodeURIComponent(requestID)}/steer`, {method: 'POST', body: '{}'}); },
      questions(id) { return request(instancePath(id) + '/questions'); },
      question(id, questionID) { return request(instancePath(id) + `/questions/${encodeURIComponent(questionID)}`); },
      answerQuestion(id, questionID, response) {
        if (!response?.request_id) throw new TypeError('mdx.agents.answerQuestion requires a stable request_id');
        return request(instancePath(id) + `/questions/${encodeURIComponent(questionID)}/answer`, {method: 'POST', body: JSON.stringify(response)});
      },
    }),

    cron: Object.freeze({
      list() { return mdx.call('cron', 'list', {}); },
      put(job, options = {}) { return mdx.call('cron', 'put', job, options); },
      remove(id, options = {}) { return mdx.call('cron', 'remove', {id}, options); },
    }),
  };

  Object.defineProperty(window, 'mdx', {value: Object.freeze(mdx), configurable: false});
  window.addEventListener('pagehide', () => {
    for (const dispose of [...dragDisposers]) dispose();
    dragResize?.disconnect(); receivedDrops.clear();
    window.removeEventListener?.('resize', publishDragTargets);
    window.removeEventListener?.('scroll', publishDragTargets, true);
    stopped = true;
    for (const watch of agentWatches) watch.dispose();
    clearTimeout(alertTimer); pendingAlerts.clear();
    clearTimeout(renewTimer);
    finishRenewal(false);
    if (streamAbort) streamAbort.abort();
  }, {once: true});
  scheduleRenewal();
})();
