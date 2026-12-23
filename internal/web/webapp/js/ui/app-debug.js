const frameStates = new WeakMap();

const MAX_CONSOLE = 500;
const MAX_TEXT = 24_000;
const MAX_HTML = 64_000;
const MAX_ELEMENTS = 120;
const MAX_QUERY_ELEMENTS = 50;
const MAX_SCRIPT = 8_000;

function clip(value, limit) {
  const text = String(value ?? '');
  return text.length > limit ? `${text.slice(0, limit)}…[truncated]` : text;
}

function serialize(value, depth = 0, seen = new WeakSet()) {
  if (typeof value === 'undefined') return '[undefined]';
  if (value === null || typeof value === 'number' || typeof value === 'boolean') return value;
  if (typeof value === 'string') return clip(value, 4_000);
  if (typeof value === 'bigint') return `${value}n`;
  if (typeof value === 'function') return `[function ${value.name || 'anonymous'}]`;
  if (depth >= 4) return '[max depth]';
  if (typeof value !== 'object') return clip(value, 2_000);
  // seen tracks only the CURRENT path (removed after recursion): the same
  // object referenced by two siblings is a DAG, not a cycle, and must render
  // both times.
  if (seen.has(value)) return '[circular]';
  seen.add(value);
  try {
    if (value instanceof Error) {
      return { name: value.name, message: value.message, stack: clip(value.stack || '', 8_000) };
    }
    if (value?.nodeType === 1 && value?.tagName) return describeElement(value);
    if (Array.isArray(value)) return value.slice(0, 100).map(item => serialize(item, depth + 1, seen));
    const out = {};
    Object.keys(value).slice(0, 100).forEach(key => {
      try { out[key] = serialize(value[key], depth + 1, seen); } catch (_) { out[key] = '[unreadable]'; }
    });
    return out;
  } finally {
    seen.delete(value);
  }
}

function stateFor(iframe, app) {
  let state = frameStates.get(iframe);
  if (!state) {
    state = { app, document: null, console: [], seq: 0, bridgeRevision: 0, bridgeWaiters: new Set(), captureStartedAt: null, pending: new Map() };
    frameStates.set(iframe, state);
  }
  state.app = app;
  return state;
}

export function getAppDebugBridgeRevision(iframe) {
  return frameStates.get(iframe)?.bridgeRevision || 0;
}

// The bridge of a new document can report after the frame's load event.
export function waitForAppDebugBridge(iframe, previousRevision, timeoutMs = 1000) {
  const state = frameStates.get(iframe);
  if (!state || state.bridgeRevision > previousRevision) return Promise.resolve();
  return new Promise(resolve => {
    const done = () => { clearTimeout(timer); state.bridgeWaiters.delete(done); resolve(); };
    const timer = setTimeout(done, timeoutMs);
    state.bridgeWaiters.add(done);
  });
}

export function rejectAppDebugPending(iframe, reason = 'App frame became unavailable during debug request') {
  const state = frameStates.get(iframe);
  if (!state?.pending?.size) return;
  for (const [id, pending] of state.pending.entries()) {
    state.pending.delete(id);
    clearTimeout(pending.timer);
    pending.reject(new Error(reason));
  }
}

export function prepareAppDebugProbe(iframe, app) {
  const state = stateFor(iframe, app);
  if (state.messageHandler) return state;
  state.messageHandler = event => {
    let frameOrigin = '';
    try { frameOrigin = new URL(iframe.src, window.location.href).origin; } catch (_) {}
    if (event.source !== iframe.contentWindow ||
        (event.origin !== 'null' && event.origin !== frameOrigin)) return;
    const message = event.data;
    if (message?.type === 'multidex:debug:response') {
      const pending = state.pending.get(message.id);
      if (!pending) return;
      state.pending.delete(message.id);
      clearTimeout(pending.timer);
      if (message.ok) pending.resolve(message.result);
      else pending.reject(new Error(message.error || 'Sandbox debug request failed'));
      return;
    }
    if (!message || message.type !== 'multidex:debug:console') return;
    if (message.bridge) {
      state.bridgeRevision = (state.bridgeRevision || 0) + 1;
      for (const done of [...state.bridgeWaiters]) done();
      state.console = [];
      state.seq = 0;
      state.captureStartedAt = message.time || new Date().toISOString();
    }
    pushConsole(state, String(message.level || 'log'), Array.isArray(message.values) ? message.values : [], {
      time: message.time || new Date().toISOString(),
      source: message.source || undefined,
      line: message.line || undefined,
      column: message.column || undefined,
      stack: message.stack || undefined,
      uncaught: !!message.uncaught,
      unhandled_rejection: !!message.unhandled_rejection,
      bridge: !!message.bridge,
    });
  };
  window.addEventListener('message', state.messageHandler);
  return state;
}

export function releaseAppDebugProbe(iframe) {
  const state = frameStates.get(iframe);
  if (state?.messageHandler) window.removeEventListener('message', state.messageHandler);
  state?.pending?.forEach(pending => {
    clearTimeout(pending.timer);
    pending.reject(new Error('App frame closed during debug request'));
  });
  if (state) for (const done of [...state.bridgeWaiters]) done();
  frameStates.delete(iframe);
}

function pushConsole(state, level, values, extra = {}) {
  state.seq += 1;
  state.console.push({
    seq: state.seq,
    time: new Date().toISOString(),
    level,
    values: values.slice(0, 20).map(value => serialize(value)),
    ...extra,
  });
  if (state.console.length > MAX_CONSOLE) state.console.splice(0, state.console.length - MAX_CONSOLE);
}

export function canAccessSameOriginDocument(iframe) {
  if (!iframe) return false;
  if (typeof iframe.getAttribute === 'function') {
    const sandbox = iframe.getAttribute('sandbox');
    if (sandbox !== null && !/\ballow-same-origin\b/.test(sandbox)) return false;
  }
  const src = typeof iframe.getAttribute === 'function' ? iframe.getAttribute('src') : (iframe.src || '');
  if (!src) return true;
  try {
    const base = window?.location?.href;
    return base ? new URL(src, base).origin === new URL(base).origin : true;
  } catch (_) {
    return false;
  }
}

export function readSameOriginDocument(iframe) {
  if (!canAccessSameOriginDocument(iframe)) return null;
  try {
    return iframe.contentDocument || null;
  } catch (_) {
    return null;
  }
}

export function installAppDebugProbe(iframe, app) {
  const state = prepareAppDebugProbe(iframe, app);
  if (!canAccessSameOriginDocument(iframe)) return state;
  let win;
  let doc;
  try {
    win = iframe.contentWindow;
    doc = iframe.contentDocument;
    if (!win || !doc) return state;
  } catch (_) {
    return state;
  }
  if (state.document === doc) return state;

  state.document = doc;
  // The server-injected bridge has already wrapped console before the app's
  // scripts. Its initial message reset the ring and its early entries must be
  // preserved when the iframe load event fires.
  if (win.__MULTIDEX_DEBUG_BRIDGE__) return state;
  state.console = [];
  state.seq = 0;
  state.captureStartedAt = new Date().toISOString();

  ['log', 'info', 'warn', 'error', 'debug'].forEach(level => {
    try {
      const original = win.console[level]?.bind(win.console);
      if (!original || original.__multidexWrapped) return;
      const wrapped = (...values) => {
        pushConsole(state, level, values);
        return original(...values);
      };
      wrapped.__multidexWrapped = true;
      win.console[level] = wrapped;
    } catch (_) {}
  });

  win.addEventListener('error', event => {
    pushConsole(state, 'error', [event.message || 'Uncaught error'], {
      source: event.filename || '', line: event.lineno || 0, column: event.colno || 0,
      stack: clip(event.error?.stack || '', 8_000), uncaught: true,
    });
  });
  win.addEventListener('unhandledrejection', event => {
    pushConsole(state, 'error', ['Unhandled promise rejection', event.reason], { unhandled_rejection: true });
  });
  return state;
}

function frameDocument(iframe, app) {
  const state = installAppDebugProbe(iframe, app);
  let doc = null;
  if (canAccessSameOriginDocument(iframe)) {
    try { doc = iframe.contentDocument; } catch (_) {}
  }
  if (!doc) throw new Error('The app frame is not same-origin or is not ready');
  return { state, doc, win: iframe.contentWindow };
}

function query(doc, selector, requireUnique = false) {
  if (!selector) return doc.body || doc.documentElement;
  try {
    const matches = doc.querySelectorAll(String(selector));
    if (requireUnique && matches.length > 1) {
      throw new Error(`Ambiguous selector matches ${matches.length} elements: ${selector}`);
    }
    const element = matches[0];
    if (!element) throw new Error(`No element matches selector: ${selector}`);
    return element;
  } catch (error) {
    if (error?.name === 'SyntaxError') throw new Error(`Invalid CSS selector: ${selector}`);
    throw error;
  }
}

function cssEscape(value) {
  if (globalThis.CSS?.escape) return globalThis.CSS.escape(value);
  return String(value).replace(/[^a-zA-Z0-9_-]/g, ch => `\\${ch}`);
}

function selectorFor(element) {
  if (!element || element.nodeType !== 1) return '';
  if (element.id) return `#${cssEscape(element.id)}`;
  const parts = [];
  let node = element;
  while (node && node.nodeType === 1 && parts.length < 5) {
    let part = node.tagName.toLowerCase();
    const name = node.getAttribute('name');
    if (name) part += `[name="${String(name).replace(/"/g, '\\"')}"]`;
    else if (node.classList.length) part += `.${[...node.classList].slice(0, 2).map(cssEscape).join('.')}`;
    const siblings = node.parentElement ? [...node.parentElement.children].filter(child => child.tagName === node.tagName) : [];
    if (siblings.length > 1) part += `:nth-of-type(${siblings.indexOf(node) + 1})`;
    parts.unshift(part);
    node = node.parentElement;
  }
  return parts.join(' > ');
}

function isVisible(element) {
  if (!element || element.nodeType !== 1) return false;
  const style = element.ownerDocument.defaultView.getComputedStyle(element);
  const rect = element.getBoundingClientRect();
  return style.display !== 'none' && style.visibility !== 'hidden' && Number(style.opacity) !== 0 && rect.width > 0 && rect.height > 0;
}

function describeElement(element, styles = []) {
  const rect = element.getBoundingClientRect();
  const rawText = String(element.innerText || element.getAttribute('aria-label') || element.textContent || '');
  const out = {
    selector: selectorFor(element),
    tag: element.tagName.toLowerCase(),
    id: element.id || undefined,
    role: element.getAttribute('role') || undefined,
    type: element.getAttribute('type') || undefined,
    name: element.getAttribute('name') || undefined,
    text: clip(rawText, 500).trim(),
    text_truncated: rawText.length > 500,
    visible: isVisible(element),
    disabled: 'disabled' in element ? !!element.disabled : undefined,
    rect: { x: Math.round(rect.x), y: Math.round(rect.y), width: Math.round(rect.width), height: Math.round(rect.height) },
  };
  if ('value' in element) {
    if (element.type === 'password') {
      out.value = '[redacted]';
    } else {
      const rawValue = String(element.value ?? '');
      out.value = clip(rawValue, 1_000);
      out.value_truncated = rawValue.length > 1_000;
    }
  }
  if ('checked' in element) out.checked = !!element.checked;
  if (styles.length) {
    const computed = element.ownerDocument.defaultView.getComputedStyle(element);
    out.styles = {};
    styles.slice(0, 20).forEach(name => { out.styles[name] = computed.getPropertyValue(name); });
  }
  Object.keys(out).forEach(key => out[key] === undefined && delete out[key]);
  return out;
}

function inspect(iframe, app, args) {
  const { state, doc, win } = frameDocument(iframe, app);
  if (args.query_all) {
    const selector = String(args.selector || '');
    if (!selector) throw new Error('app.inspect query_all requires args.selector');
    let elements;
    try { elements = doc.querySelectorAll(selector); }
    catch (_) { throw new Error(`Invalid CSS selector: ${selector}`); }
    const limit = Math.max(1, Math.min(MAX_QUERY_ELEMENTS, Number(args.limit) || 20));
    const styles = Array.isArray(args.styles) ? args.styles.map(String) : [];
    const matches = [...elements].slice(0, limit).map(element => describeElement(element, styles));
    return {
      app,
      title: doc.title,
      url: win.location.pathname + win.location.search + win.location.hash,
      selector,
      count: elements.length,
      matches,
      truncated: elements.length > limit,
      fields_truncated: matches.some(element => element.text_truncated || element.value_truncated),
    };
  }
  const root = query(doc, args.selector, !!args.require_unique);
  const styles = Array.isArray(args.styles) ? args.styles.map(String) : [];
  const interactiveSelector = 'a[href],button,input,select,textarea,[contenteditable="true"],[role="button"],[role="link"],[tabindex]';
  const interactive = [...root.querySelectorAll(interactiveSelector)].slice(0, MAX_ELEMENTS)
    .map(element => describeElement(element));
  const target = describeElement(root, styles);
  const result = {
    app,
    title: doc.title,
    url: win.location.pathname + win.location.search + win.location.hash,
    ready_state: doc.readyState,
    viewport: { width: win.innerWidth, height: win.innerHeight, scroll_x: win.scrollX, scroll_y: win.scrollY },
    target,
    text: clip(root.innerText || root.textContent || '', MAX_TEXT).trim(),
    interactive,
    interactive_truncated: root.querySelectorAll(interactiveSelector).length > interactive.length,
    fields_truncated: target.text_truncated || target.value_truncated ||
      interactive.some(element => element.text_truncated || element.value_truncated),
    console_errors: state.console.filter(entry => entry.level === 'error').slice(-20),
    capture_started_at: state.captureStartedAt,
  };
  if (args.include_html) result.html = clip(root.outerHTML || '', MAX_HTML);
  return result;
}

function consoleEntries(iframe, app, args) {
  const state = installAppDebugProbe(iframe, app);
  const tail = Math.max(1, Math.min(500, Number(args.tail) || 100));
  const levels = Array.isArray(args.levels) && args.levels.length ? new Set(args.levels.map(String)) : null;
  const since = Number(args.since_seq) || 0;
  const matches = state.console.filter(entry => entry.seq > since && (!levels || levels.has(entry.level))).slice(-tail);
  const entries = [];
  let bytes = 0;
  for (let i = matches.length - 1; i >= 0; i -= 1) {
    const size = JSON.stringify(matches[i]).length;
    if (bytes + size > 160_000) break;
    entries.unshift(matches[i]);
    bytes += size;
  }
  return {
    entries,
    truncated: entries.length < matches.length,
    latest_seq: state.seq,
    capture_started_at: state.captureStartedAt,
    note: 'Static web apps capture startup output after app.open enables the debug bridge; server-app capture begins after the frame load event.',
  };
}

function sandboxDebugRequest(iframe, app, tool, args) {
  const state = prepareAppDebugProbe(iframe, app);
  const id = `${Date.now().toString(36)}-${crypto.getRandomValues(new Uint32Array(2)).join('-')}`;
  const timeout = Math.max(1000, Math.min(35000, Number(args?.timeout_ms) + 2000 || 17000));
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      state.pending.delete(id);
      // The request was dispatched; losing its receipt does not cancel the
      // operation in the isolated frame. Keep this outcome typed at its source.
      reject(Object.assign(new Error(`Sandbox debug request timed out after ${timeout}ms`), {
        timed_out: true, may_have_executed: true,
      }));
    }, timeout);
    state.pending.set(id, {resolve, reject, timer});
    iframe.contentWindow?.postMessage({type: 'multidex:debug:request', id, tool, args}, '*');
  });
}

function networkEntries(iframe, app, args) {
  const { win } = frameDocument(iframe, app);
  const tail = Math.max(1, Math.min(500, Number(args.tail) || 100));
  const entries = win.performance.getEntriesByType('resource').slice(-tail).map(entry => ({
    name: clip(entry.name, 2_000),
    type: entry.initiatorType || 'resource',
    start_ms: Math.round(entry.startTime * 100) / 100,
    duration_ms: Math.round(entry.duration * 100) / 100,
    transfer_size: entry.transferSize || 0,
    encoded_size: entry.encodedBodySize || 0,
    decoded_size: entry.decodedBodySize || 0,
    response_status: entry.responseStatus || undefined,
  }));
  const navigation = win.performance.getEntriesByType('navigation')[0];
  const result = {
    navigation: navigation ? {
      type: navigation.type,
      duration_ms: Math.round(navigation.duration * 100) / 100,
      dom_content_loaded_ms: Math.round(navigation.domContentLoadedEventEnd * 100) / 100,
      load_ms: Math.round(navigation.loadEventEnd * 100) / 100,
      transfer_size: navigation.transferSize || 0,
      response_status: navigation.responseStatus || undefined,
    } : null,
    entries,
  };
  if (args.clear) win.performance.clearResourceTimings();
  return result;
}

function setElementValue(element, value) {
  const view = element.ownerDocument.defaultView;
  const proto = element instanceof view.HTMLTextAreaElement ? view.HTMLTextAreaElement.prototype
    : element instanceof view.HTMLInputElement ? view.HTMLInputElement.prototype : null;
  const setter = proto && Object.getOwnPropertyDescriptor(proto, 'value')?.set;
  if (setter) setter.call(element, value); else element.value = value;
}

function actionResult(element) {
  return { ok: true, element: describeElement(element) };
}

async function waitFor(iframe, app, args) {
  const timeout = Math.max(100, Math.min(30_000, Number(args.timeout_ms) || 5_000));
  const state = String(args.state || 'visible');
  const selector = String(args.selector || '');
  if (!selector) throw new Error('app.wait requires args.selector');
  const expectedText = args.text == null ? null : String(args.text);
  const started = Date.now();
  while (Date.now() - started <= timeout) {
    const { doc } = frameDocument(iframe, app);
    let element;
    try {
      const matches = doc.querySelectorAll(selector);
      if (args.require_unique && matches.length > 1) {
        throw new Error(`Ambiguous selector matches ${matches.length} elements: ${selector}`);
      }
      element = matches[0];
    } catch (error) {
      if (error?.name === 'SyntaxError') throw new Error(`Invalid CSS selector: ${selector}`);
      throw error;
    }
    const attached = !!element;
    const visible = attached && isVisible(element);
    const textMatches = expectedText == null || (attached && (element.innerText || element.textContent || '').includes(expectedText));
    const matched = state === 'attached' ? attached && textMatches
      : state === 'detached' ? !attached
      : state === 'hidden' ? (!attached || !visible)
      : visible && textMatches;
    if (matched) return { matched: true, state, elapsed_ms: Date.now() - started, element: element ? describeElement(element) : null };
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  throw new Error(`Timed out waiting for ${selector} to become ${state}`);
}

async function runScript(iframe, app, args) {
  const script = String(args.script || '');
  if (!script.trim()) throw new Error('app.run_script requires args.script');
  if (script.length > MAX_SCRIPT) throw new Error(`Debug script exceeds ${MAX_SCRIPT} characters`);
  const timeout = Math.max(100, Math.min(10_000, Number(args.timeout_ms) || 3_000));
  const { win } = frameDocument(iframe, app);
  const fn = win.Function(`"use strict"; return (async function () {\n${script}\n}).call(this);`);
  let timer;
  try {
    const result = await Promise.race([
      fn.call(win),
      new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(`Script timed out after ${timeout}ms`)), timeout); }),
    ]);
    return { value: serialize(result) };
  } finally {
    clearTimeout(timer);
  }
}

export async function executeAppDebugTool(iframe, app, tool, args = {}) {
  if (!iframe || iframe.isConnected === false || iframe.inert || iframe.classList?.contains?.('app-iframe--frozen')) {
    throw new Error(`App "${app}" frame is frozen or unavailable`);
  }
  if (tool === 'app.console') return consoleEntries(iframe, app, args);
  let doc;
  let win;
  try {
    ({ doc, win } = frameDocument(iframe, app));
  } catch (_) {
    return sandboxDebugRequest(iframe, app, tool, args);
  }
  switch (tool) {
    case 'app.inspect': return inspect(iframe, app, args);
    case 'app.network': return networkEntries(iframe, app, args);
    case 'app.click': {
      const element = query(doc, args.selector, !!args.require_unique);
      element.scrollIntoView({ block: 'center', inline: 'center' });
      element.focus?.();
      element.click();
      return actionResult(element);
    }
    case 'app.type': {
      const element = query(doc, args.selector, !!args.require_unique);
      element.focus?.();
      const text = String(args.text ?? '');
      if (element.isContentEditable) {
        element.textContent = args.clear === false ? `${element.textContent || ''}${text}` : text;
      } else if ('value' in element) {
        setElementValue(element, args.clear === false ? `${element.value || ''}${text}` : text);
      } else {
        throw new Error('Target element has no editable value');
      }
      element.dispatchEvent(new win.Event('input', { bubbles: true, composed: true }));
      element.dispatchEvent(new win.Event('change', { bubbles: true, composed: true }));
      return actionResult(element);
    }
    case 'app.select': {
      const element = query(doc, args.selector, !!args.require_unique);
      if (!(element instanceof win.HTMLSelectElement)) throw new Error('Target element is not a select');
      setElementValue(element, String(args.value ?? ''));
      element.dispatchEvent(new win.Event('input', { bubbles: true }));
      element.dispatchEvent(new win.Event('change', { bubbles: true }));
      return actionResult(element);
    }
    case 'app.key': {
      const element = args.selector ? query(doc, args.selector, !!args.require_unique) : (doc.activeElement || doc.body);
      element.focus?.();
      const init = { key: String(args.key || ''), code: String(args.code || ''), bubbles: true, cancelable: true,
        ctrlKey: !!args.ctrl, altKey: !!args.alt, shiftKey: !!args.shift, metaKey: !!args.meta };
      element.dispatchEvent(new win.KeyboardEvent('keydown', init));
      element.dispatchEvent(new win.KeyboardEvent('keyup', init));
      return actionResult(element);
    }
    case 'app.scroll': {
      if (args.selector) {
        const element = query(doc, args.selector, !!args.require_unique);
        element.scrollIntoView({ block: args.block || 'center', inline: 'nearest' });
        return actionResult(element);
      }
      win.scrollTo({ left: Number(args.x) || 0, top: Number(args.y) || 0, behavior: 'instant' });
      return { ok: true, scroll_x: win.scrollX, scroll_y: win.scrollY };
    }
    case 'app.wait': return waitFor(iframe, app, args);
    case 'app.run_script': return runScript(iframe, app, args);
    default: throw new Error(`Unsupported browser debug tool: ${tool}`);
  }
}
