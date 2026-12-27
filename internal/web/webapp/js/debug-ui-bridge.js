import { api, eventWindowID, listen } from './api.js';
const defaultAppRunner = async (app, tool, args, context) => { const module = await import('./ui/apps.js'); context?.assertCurrent?.(); return module.runAppDebugTool(app, tool, args, context); };

const MAX_ACTION_BYTES = 64 * 1024;
const MAX_RESULT_BYTES = 128 * 1024;
const MAX_SELECTOR = 2_048;
const MAX_TEXT = 20_000;
const MAX_CONTEXT_HASH_BYTES = 16 * 1024 * 1024;
const MAX_ERROR = 4_000;
const MAX_SEEN_ACTIONS = 512;
const MAX_RETIRED_GENERATIONS = 32;

const ACTION_TO_TOOL = Object.freeze({
  snapshot: 'app.inspect',
  query: 'app.inspect',
  click: 'app.click',
  fill: 'app.type',
  press: 'app.key',
  scroll_into_view: 'app.scroll',
  wait_for: 'app.wait',
});

const SHELL_QUERY_SELECTORS = new Set(['#agent-panel', '#agentMessages', '#agentHistory', '#agentStatus', '#agentSettings', '#agentProviderDisplay', '#agentModelSelect', '#agentBuiltinDownload', '#providerSettings', '#providerBuiltin', '#section-settings', '.main-content',
  '#agentCtxLogOpen', '#section-contextlog', '#contextLogBody', '.ctxlog', '.ctxlog-meta',
  '.ctxlog-entry--checkpoint', '.ctxlog-entry--checkpoint > .ctxlog-content', '.agent-mode-chip--context', '.agent-worker', '.agent-worker .agent-file-body',
  '.ctxlog-entry[data-field="dispatch/1"]', '.ctxlog-entry[data-field="reasoning"]', '.ctxlog-entry[data-field="final"]',
  '.ctxlog-entry[data-field="dispatch/1"] > .ctxlog-content', '.ctxlog-entry[data-field="reasoning"] > .ctxlog-content', '.ctxlog-entry[data-field="final"] > .ctxlog-content']);
const SHELL_SCROLL_SELECTORS = new Set(['#agentMessages', '#agentHistoryList', '#agentSettings', '.main-content']);
const SHELL_CONTEXT_HASH_SELECTORS = new Set([
  '.ctxlog-entry--checkpoint > .ctxlog-content',
  '.ctxlog-entry[data-field="dispatch/1"] > .ctxlog-content',
  '.ctxlog-entry[data-field="reasoning"] > .ctxlog-content',
  '.ctxlog-entry[data-field="final"] > .ctxlog-content',
]);
const SHELL_CLICK_SELECTORS = new Set(['#agent-fab', '#agent-close', '#agent-history-toggle', '#agent-gear', '.nav-item[data-section="settings"]',
  '#agentCtxLogOpen', '.ctxlog-entry--checkpoint > summary', '.agent-worker summary', '.ctxlog-entry[data-field="dispatch/1"] > summary', '.ctxlog-entry[data-field="reasoning"] > summary', '.ctxlog-entry[data-field="final"] > summary']);
const MAX_SHELL_SCROLL_OFFSET = 10 * 1024 * 1024;

const windowID = eventWindowID;
const seenActionIDs = new Set();
const seenActionOrder = [];
const retiredGenerationKeys = new Set();
const retiredGenerationOrder = [];
const retiredEpochs = new Set();
const retiredEpochOrder = [];
let initialized = false;
let disposed = false;
let appRunner = defaultAppRunner;
let captureTarget = null;
let allowShell = true;
let actionGenerationKey = '';
let currentEpoch = '';
let currentGeneration = 0;
let lastQueuedSeq = 0;
let actionQueue = Promise.resolve();

function jsonBytes(value) {
  return new TextEncoder().encode(JSON.stringify(value)).length;
}

function clip(value, limit) {
  const text = String(value ?? '');
  return text.length > limit ? `${text.slice(0, limit)}…[truncated]` : text;
}

function boundedString(value, limit, label, { required = false } = {}) {
  const text = String(value ?? '');
  if (required && !text) throw new Error(`${label} is required`);
  if (text.length > limit) throw new Error(`${label} exceeds ${limit} characters`);
  return text;
}

function rememberActionID(actionID) {
  if (seenActionIDs.has(actionID)) return false;
  seenActionIDs.add(actionID);
  seenActionOrder.push(actionID);
  if (seenActionOrder.length > MAX_SEEN_ACTIONS) {
    seenActionIDs.delete(seenActionOrder.shift());
  }
  return true;
}

function adoptActionGeneration(value, epochValue) {
  const generation = Number(value);
  if (!Number.isSafeInteger(generation) || generation <= 0) return false;
  const epoch = String(epochValue || '');
  if (!/^[A-Za-z0-9_-]{8,128}$/.test(epoch)) return false;
  const key = `${epoch}:${generation}`;
  if (key === actionGenerationKey) return true;
  // Sequence numbers are monotonic within one server lifetime, including
  // generations skipped by this client or evicted from the small tuple cache.
  if (epoch === currentEpoch && generation < currentGeneration) return false;
  if (retiredEpochs.has(epoch)) return false;
  if (retiredGenerationKeys.has(key)) return false;
  if (currentEpoch && epoch !== currentEpoch) {
    retiredEpochs.add(currentEpoch);
    retiredEpochOrder.push(currentEpoch);
    if (retiredEpochOrder.length > MAX_RETIRED_GENERATIONS) retiredEpochs.delete(retiredEpochOrder.shift());
  }
  if (actionGenerationKey) {
    retiredGenerationKeys.add(actionGenerationKey);
    retiredGenerationOrder.push(actionGenerationKey);
    if (retiredGenerationOrder.length > MAX_RETIRED_GENERATIONS) {
      retiredGenerationKeys.delete(retiredGenerationOrder.shift());
    }
  }
  actionGenerationKey = key;
  currentEpoch = epoch;
  currentGeneration = generation;
  lastQueuedSeq = 0;
  seenActionIDs.clear();
  seenActionOrder.length = 0;
  return true;
}

function onDebugConnection(payload) {
  if (payload?.window_id !== windowID) return;
  // The shell window survives a backend restart, while the backend's action
  // sequence starts from zero. The connected event normally establishes the
  // ownership generation before dispatch; each action repeats that generation
  // so a listener attached after connected can recover the same boundary.
  adoptActionGeneration(payload.generation, payload.generation_epoch);
}

function selectorArg(args, action) {
  const selector = String(args?.selector || '').trim();
  if (!selector) throw new Error(`${action} requires args.selector`);
  if (selector.length > MAX_SELECTOR) throw new Error(`Selector exceeds ${MAX_SELECTOR} characters`);
  return selector;
}

function normalizedToolArgs(action, rawArgs) {
  const args = rawArgs && typeof rawArgs === 'object' && !Array.isArray(rawArgs) ? rawArgs : {};
  switch (action) {
    case 'snapshot':
      return {
        styles: Array.isArray(args.styles) ? args.styles.slice(0, 20).map(value => clip(value, 128)) : [],
        include_html: false,
      };
    case 'query': {
      const limit = Number(args.limit) || 20;
      if (!Number.isInteger(limit) || limit < 1 || limit > 50) {
        throw new Error('query limit must be an integer between 1 and 50');
      }
      return {
        selector: selectorArg(args, action),
        styles: Array.isArray(args.styles) ? args.styles.slice(0, 20).map(value => clip(value, 128)) : [],
        include_html: false,
        query_all: true,
        limit,
      };
    }
    case 'click':
      return { selector: selectorArg(args, action), require_unique: true };
    case 'fill':
      return {
        selector: selectorArg(args, action),
        text: boundedString(args.text ?? args.value ?? '', MAX_TEXT, 'fill text'),
        clear: args.clear !== false,
        require_unique: true,
      };
    case 'press':
      return {
        selector: selectorArg(args, action),
        key: boundedString(args.key, 64, 'press key', { required: true }),
        code: boundedString(args.code || '', 64, 'press code'),
        ctrl: !!args.ctrl,
        alt: !!args.alt,
        shift: !!args.shift,
        meta: !!args.meta,
        require_unique: true,
      };
    case 'scroll_into_view': {
      const block = ['start', 'center', 'end', 'nearest'].includes(args.block) ? args.block : 'center';
      return { selector: selectorArg(args, action), block, require_unique: true };
    }
    case 'wait_for': {
      const state = ['visible', 'hidden', 'attached', 'detached'].includes(args.state) ? args.state : 'visible';
      return {
        selector: selectorArg(args, action),
        state,
        text: args.text == null ? undefined : boundedString(args.text, MAX_TEXT, 'wait text'),
        timeout_ms: Math.max(100, Math.min(30_000, Number(args.timeout_ms) || 5_000)),
        require_unique: true,
      };
    }
    default:
      throw new Error(`Unsupported UI action: ${action}`);
  }
}

async function runUIAction(payload, assertCurrent = () => {}, target = undefined) {
  assertCurrent();
  const scope = String(payload.scope || '').trim();
  if (scope === 'shell') {
    if (!allowShell) throw new Error('Shell actions are unavailable in this module window');
    return runShellAction(payload);
  }
  if (scope) throw new Error('Unsupported UI action scope');
  const moduleName = String(payload.module || '').trim();
  const action = String(payload.action || '').trim();
  if (!moduleName || moduleName.length > 256) throw new Error('UI action requires a valid module');
  const tool = ACTION_TO_TOOL[action];
  if (!tool) throw new Error(`Unsupported UI action: ${action}`);
  const args = normalizedToolArgs(action, payload.args);

  // The main shell prepares its tab; a detached host prepares only its existing
  // document. Both use the same bounded action vocabulary and receipts.
  const context = {assertCurrent, target, preserveWindow: true};
  const opened = await appRunner(moduleName, 'app.open', {}, context);
  assertCurrent();
  const result = await appRunner(moduleName, tool, args, context);
  assertCurrent();
  return { ...result, frame_on_open: opened.frame };
}

function shellNumber(value) {
  const number = Number(value);
  return Number.isFinite(number) ? number : 0;
}

function shellOwnHidden(element) {
  return !!element.hidden || !!element.classList?.contains('hidden');
}

function shellVisibility(element) {
  let ownHidden = shellOwnHidden(element);
  let ancestorHidden = false;
  let styleHidden = false;
  let rectsObserved = false;
  let rectsVisible = true;
  for (let current = element; current; current = current.parentElement) {
    if (current !== element && shellOwnHidden(current)) ancestorHidden = true;
    if (typeof current.getClientRects === 'function') {
      rectsObserved = true;
      if (current.getClientRects().length === 0) rectsVisible = false;
    }
    if (typeof window !== 'undefined' && typeof window.getComputedStyle === 'function') {
      const style = window.getComputedStyle(current);
      if (style?.display === 'none' || style?.visibility === 'hidden' || style?.visibility === 'collapse') styleHidden = true;
    }
  }
  const hidden = ownHidden || ancestorHidden || styleHidden || (rectsObserved && !rectsVisible);
  return {
    own_hidden: ownHidden,
    ancestor_hidden: ancestorHidden,
    hidden,
    visible: hidden ? false : rectsObserved ? true : null,
    visibility_observed: rectsObserved,
  };
}

function shellText(value) {
  const text = String(value ?? '');
  return { text: clip(text, MAX_TEXT), text_truncated: text.length > MAX_TEXT };
}

function shellMetrics(element) {
  const scrollHeight = shellNumber(element.scrollHeight);
  const clientHeight = shellNumber(element.clientHeight);
  return {
    scroll_height: scrollHeight,
    client_height: clientHeight,
    scroll_top: shellNumber(element.scrollTop),
    scroll_max: Math.max(0, scrollHeight - clientHeight),
  };
}

function shellGeometry(element) {
  const observed = typeof element?.getBoundingClientRect === 'function' ? element.getBoundingClientRect() : null;
  const rect = observed ? {x: shellNumber(observed.x), y: shellNumber(observed.y), width: shellNumber(observed.width), height: shellNumber(observed.height)} : null;
  const style = element && typeof window !== 'undefined' && typeof window.getComputedStyle === 'function' ? window.getComputedStyle(element) : null;
  // Fixed presentation fields only: no input values, arbitrary properties or HTML.
  const computedStyle = style ? {
    font_size: clip(style.fontSize || '', 64), font_family: clip(style.fontFamily || '', 256),
    line_height: clip(style.lineHeight || '', 64), padding: clip(style.padding || '', 128),
    border_radius: clip(style.borderRadius || '', 128),
  } : null;
  return {rect, rect_observed: !!observed, computed_style: computedStyle};
}

function shellPanelOpen() {
  const panel = document.querySelector('#agent-panel');
  return panel?.classList?.contains('open') ?? null;
}
function shellSettingsActive() {
  const panel = document.querySelector('#section-settings');
  return panel?.classList?.contains('active') ?? null;
}

function shellElement(payload, selectors, label) {
  if (String(payload.module || '').trim()) throw new Error('Shell UI scope does not accept module');
  const selector = selectorArg(payload.args, label);
  if (!selectors.has(selector)) throw new Error(`${label} selector is not allowlisted`);
  const element = document.querySelector(selector);
  return { selector, element };
}

function shellContextIdentity(element) {
  const root = element.closest?.('.ctxlog')?.dataset;
  const entry = element.closest?.('.ctxlog-entry')?.dataset;
  return { session_id: clip(root?.sessionId || '', 128), call_id: clip(root?.callId || '', 128),
    seq: clip(root?.seq || '', 32), bytes: clip(root?.bytes || '', 32),
    field: clip(entry?.field || '', 32), checkpoint_id: clip(entry?.checkpointId || '', 128) };
}

async function shellContextHash(selector, element) {
  if (!SHELL_CONTEXT_HASH_SELECTORS.has(selector)) return {};
  const unavailable = reason => ({text_content_hash_observed: false, text_content_hash_reason: reason});
  const text = element.textContent;
  if (typeof text !== 'string' || !globalThis.crypto?.subtle) return unavailable('unavailable');
  if (text.length > MAX_CONTEXT_HASH_BYTES) return unavailable('byte_limit');
  const bytes = new TextEncoder().encode(text);
  if (bytes.length > MAX_CONTEXT_HASH_BYTES) return unavailable('byte_limit');
  const identity = shellContextIdentity(element);
  let digest;
  try { digest = await globalThis.crypto.subtle.digest('SHA-256', bytes); }
  catch (_) { return unavailable('unavailable'); }
  // The asynchronous digest cannot attest a replacement selection or a lazy
  // field that changed while being read. No extra text or arbitrary DOM access.
  if (element.isConnected === false || document.querySelector(selector) !== element || element.textContent !== text ||
      JSON.stringify(shellContextIdentity(element)) !== JSON.stringify(identity)) return unavailable('changed');
  return {text_content_hash_observed: true, text_content_bytes: bytes.length,
    text_content_sha256: Array.from(new Uint8Array(digest), byte => byte.toString(16).padStart(2, '0')).join(''),
    context_identity: identity};
}

async function runShellQuery(payload) {
  if (String(payload.action || '').trim() !== 'query') throw new Error('Shell UI scope supports only query, scroll, or click');
  const { selector, element } = shellElement(payload, SHELL_QUERY_SELECTORS, 'shell query');
  if (!element) return {
    scope: 'shell', selector, exists: false, own_hidden: false, ancestor_hidden: false,
    hidden: true, visible: false, visibility_observed: false,
    checked: null, spinner_count: 0, text: '', text_truncated: false,
    scroll_height: 0, client_height: 0, scroll_top: 0, scroll_max: 0, settings_active: shellSettingsActive(),
    panel_open: shellPanelOpen(), ...shellGeometry(null),
  };
  const classList = element.classList;
  const ownSpinner = classList?.contains('btn-spinner') ? 1 : 0;
  const descendants = typeof element.querySelectorAll === 'function' ? element.querySelectorAll('.btn-spinner').length : 0;
  const result = {
    scope: 'shell', selector, exists: true,
    ...shellVisibility(element),
    checked: typeof element.checked === 'boolean' ? element.checked : null,
    spinner_count: ownSpinner + descendants,
    ...shellText(element.innerText ?? element.textContent ?? ''),
    ...shellMetrics(element), ...shellGeometry(element),
    panel_open: shellPanelOpen(),
    settings_active: shellSettingsActive(),
  };
  return {...result, ...await shellContextHash(selector, element)};
}

function runShellScroll(payload) {
  if (String(payload.action || '').trim() !== 'scroll') throw new Error('Shell UI scope supports only query, scroll, or click');
  const args = payload.args && typeof payload.args === 'object' ? payload.args : {};
  const position = String(args.position || '').trim();
  const validKeys = position === 'offset' ? ['selector', 'position', 'offset'] : ['selector', 'position'];
  if (Object.keys(args).some(key => !validKeys.includes(key))) throw new Error('shell scroll received an unsupported argument');
  if (!['top', 'bottom', 'offset'].includes(position)) throw new Error('shell scroll position must be top, bottom, or offset');
  const { selector, element } = shellElement(payload, SHELL_SCROLL_SELECTORS, 'shell scroll');
  if (!element) throw new Error('shell scroll target is not attached');
  let offset = null;
  if (position === 'offset') {
    offset = args.offset;
    if (!Number.isSafeInteger(offset) || offset < 0 || offset > MAX_SHELL_SCROLL_OFFSET) throw new Error(`shell scroll offset must be an integer between 0 and ${MAX_SHELL_SCROLL_OFFSET}`);
  }
  const before = shellMetrics(element);
  const target = position === 'top' ? 0 : position === 'bottom' ? before.scroll_max : Math.min(offset, before.scroll_max);
  element.scrollTop = target;
  // This is programmatic DOM control, not a hardware mouse gesture. The
  // normal scroll listener receives the event and observes the new position.
  // Application-specific follow or layout policies remain with their owners.
  const event = typeof Event === 'function' ? new Event('scroll') : { type: 'scroll' };
  const scrollEventDispatched = typeof element.dispatchEvent === 'function' ? element.dispatchEvent(event) !== false : false;
  return { scope: 'shell', selector, action: 'scroll', position, offset, programmatic: true, scroll_event_dispatched: scrollEventDispatched, before, after: shellMetrics(element) };
}

function shellClickReadout(element) {
  return {
    target_visible: shellVisibility(element).visible,
    panel_open: shellPanelOpen(),
    aria_expanded: element.getAttribute?.('aria-expanded') ?? null,
    settings_active: shellSettingsActive(),
  };
}
function runShellClick(payload) {
  if (String(payload.action || '').trim() !== 'click') throw new Error('Shell UI scope supports only query, scroll, or click');
  const args = payload.args && typeof payload.args === 'object' ? payload.args : {};
  if (Object.keys(args).some(key => key !== 'selector')) throw new Error('shell click received an unsupported argument');
  const { selector, element } = shellElement(payload, SHELL_CLICK_SELECTORS, 'shell click');
  if (!element || typeof element.click !== 'function') throw new Error('shell click target is not attached');
  const before = shellClickReadout(element);
  // This dispatches the control's existing application handler. It is
  // programmatic DOM control, never a synthesized hardware interaction.
  element.click();
  return { scope: 'shell', selector, action: 'click', programmatic: true, before, after: shellClickReadout(element) };
}

function runShellAction(payload) {
  const action = String(payload.action || '').trim();
  if (action === 'query') return runShellQuery(payload);
  if (action === 'scroll') return runShellScroll(payload);
  if (action === 'click') return runShellClick(payload);
  throw new Error('Shell UI scope supports only query, scroll, or click');
}

const MAX_CLIENT_SNAPSHOT_BYTES = 96 * 1024;

function boundedTerminal(payload, ok, value, code = '') {
  const identity = {
    window_id: windowID,
    generation_epoch: payload.generation_epoch,
    generation: payload.generation,
    seq: payload.seq,
  };
  let body = ok
    ? { ...identity, ok: true, result: value }
    : { ...identity, ok: false, code: code || 'failed', error: clip(value, MAX_ERROR) };
  try {
    const limit = ok ? MAX_CLIENT_SNAPSHOT_BYTES : MAX_RESULT_BYTES;
    if (jsonBytes(body) <= limit) return body;
  } catch (_) {}
  body = {
    ...identity,
    ok: false,
    code: 'result_too_large',
    error: `UI action result exceeds ${MAX_CLIENT_SNAPSHOT_BYTES} bytes`,
  };
  return body;
}

async function postTerminal(payload, ok, value, code = '') {
  const actionID = encodeURIComponent(String(payload.action_id));
  const body = boundedTerminal(payload, ok, value, code);
  try {
    await api('POST', `/api/v1/debug-ui/actions/${actionID}/result`, body);
  } catch (err) {
    // Result delivery is not an interaction: send one compact error if the
    // success payload was rejected (for example HTTP 413 after escaping) so
    // the window does not remain stuck waiting on an inflight action.
    if (body.ok) {
      const fallback = boundedTerminal(payload, false, err?.message || 'Failed to deliver UI action result', 'result_delivery_failed');
      try { await api('POST', `/api/v1/debug-ui/actions/${actionID}/result`, fallback); } catch (_) {}
    }
  }
}

async function executeQueuedAction(payload, target) {
  const assertCurrent = () => {
    if (disposed || `${payload.generation_epoch}:${payload.generation}` !== actionGenerationKey) {
      throw new Error('UI window generation changed before the action completed');
    }
  };
  try {
    const result = await runUIAction(payload, assertCurrent, target);
    await postTerminal(payload, true, result);
  } catch (error) {
    const message = error?.message || String(error);
    const code = message.startsWith('Ambiguous selector')
      ? 'ambiguous'
      : /timed out/i.test(message) ? 'timeout' : 'failed';
    await postTerminal(payload, false, message, code);
  }
}

function onUIAction(payload) {
  if (disposed) return;
  if (payload?.window_id !== windowID) return;
  // The server routes an action only to the exact live SSE generation. Trust
  // that binding, not delivery order between the connected event and this
  // listener: a first action can establish a generation by itself.
  if (!adoptActionGeneration(payload.generation, payload.generation_epoch)) return;
  const actionID = String(payload.action_id || '');
  const seq = Number(payload.seq);
  if (!actionID || actionID.length > 256 || !Number.isSafeInteger(seq) || seq <= 0) return;
  if (!rememberActionID(actionID)) return;
  if (seq <= lastQueuedSeq) {
    actionQueue = actionQueue.then(() => postTerminal(payload, false, `Non-monotonic UI action sequence: ${seq}`));
    return;
  }
  lastQueuedSeq = seq;
  if (jsonBytes(payload) > MAX_ACTION_BYTES) {
    actionQueue = actionQueue.then(() => postTerminal(payload, false, `UI action exceeds ${MAX_ACTION_BYTES} bytes`));
    return;
  }
  const target = captureTarget?.();
  actionQueue = actionQueue.then(() => executeQueuedAction(payload, target));
}

export function initDebugUIBridge({runAppTool = defaultAppRunner, shell = true} = {}) {
  if (initialized) return;
  if (typeof runAppTool !== 'function') throw new TypeError('UI bridge requires an app runner');
  initialized = true;
  appRunner = runAppTool;
  captureTarget = typeof runAppTool.captureTarget === 'function' ? runAppTool.captureTarget : null;
  allowShell = shell;
  const stopConnected = listen('connected', event => onDebugConnection(event.payload));
  const stopActions = listen('debug_ui_action', event => onUIAction(event.payload));
  return () => { disposed = true; stopConnected(); stopActions(); };
}
