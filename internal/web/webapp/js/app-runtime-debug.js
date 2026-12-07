(() => {
  if (window.__MULTIDEX_DEBUG_BRIDGE__) return;
  window.__MULTIDEX_DEBUG_BRIDGE__ = true;

  const clip = (value, limit = 4000) => {
    const text = String(value ?? '');
    return text.length > limit ? `${text.slice(0, limit)}…[truncated]` : text;
  };
  const consoleLog = [];
  const encode = (value, depth = 0, seen = new WeakSet()) => {
    if (value == null || ['number', 'boolean'].includes(typeof value)) return value;
    if (typeof value === 'string') return clip(value);
    if (typeof value === 'bigint') return `${value}n`;
    if (typeof value === 'undefined') return '[undefined]';
    if (typeof value === 'function') return `[function ${value.name || 'anonymous'}]`;
    if (depth >= 3) return '[max depth]';
    if (typeof value !== 'object') return clip(value);
    if (seen.has(value)) return '[circular]';
    seen.add(value);
    if (value instanceof Error) return { name: value.name, message: value.message, stack: clip(value.stack || '', 8000) };
    if (value?.nodeType === 1 && value?.tagName) {
      return { tag: value.tagName.toLowerCase(), id: value.id || undefined, text: clip(value.textContent || '', 500) };
    }
    if (Array.isArray(value)) return value.slice(0, 100).map(item => encode(item, depth + 1, seen));
    const out = {};
    Object.keys(value).slice(0, 100).forEach(key => {
      try { out[key] = encode(value[key], depth + 1, seen); } catch (_) { out[key] = '[unreadable]'; }
    });
    return out;
  };
  const send = payload => {
    // Sandboxed frames have an opaque target origin. The shell accepts only
    // messages whose source is the exact iframe window, so no secret rides in
    // this wildcard delivery.
    try { parent.postMessage({ type: 'multidex:debug:console', ...payload }, '*'); } catch (_) {}
  };
  const recordConsole = entry => {
    consoleLog.push(entry);
    if (consoleLog.length > 500) consoleLog.splice(0, consoleLog.length - 500);
    send(entry);
  };

  ['log', 'info', 'warn', 'error', 'debug'].forEach(level => {
    const original = console[level]?.bind(console);
    if (!original) return;
    console[level] = (...values) => {
      const entry = { level, values: values.map(value => encode(value)), time: new Date().toISOString() };
      recordConsole(entry);
      return original(...values);
    };
  });
  addEventListener('error', event => recordConsole({
    level: 'error', values: [event.message || 'Uncaught error'], time: new Date().toISOString(),
    source: event.filename || '', line: event.lineno || 0, column: event.colno || 0,
    stack: clip(event.error?.stack || '', 8000), uncaught: true,
  }));
  addEventListener('unhandledrejection', event => recordConsole({
    level: 'error', values: ['Unhandled promise rejection', encode(event.reason)],
    time: new Date().toISOString(), unhandled_rejection: true,
  }));

  const cssEscape = value => globalThis.CSS?.escape
    ? globalThis.CSS.escape(value)
    : String(value).replace(/[^a-zA-Z0-9_-]/g, ch => `\\${ch}`);
  const selectorFor = element => {
    if (!element || element.nodeType !== 1) return '';
    if (element.id) return `#${cssEscape(element.id)}`;
    const parts = [];
    let node = element;
    while (node && node.nodeType === 1 && parts.length < 5) {
      let part = node.tagName.toLowerCase();
      if (node.classList.length) part += `.${[...node.classList].slice(0, 2).map(cssEscape).join('.')}`;
      const siblings = node.parentElement
        ? [...node.parentElement.children].filter(child => child.tagName === node.tagName)
        : [];
      if (siblings.length > 1) part += `:nth-of-type(${siblings.indexOf(node) + 1})`;
      parts.unshift(part);
      node = node.parentElement;
    }
    return parts.join(' > ');
  };
  const visible = element => {
    if (!element || element.nodeType !== 1) return false;
    const style = getComputedStyle(element);
    const rect = element.getBoundingClientRect();
    return style.display !== 'none' && style.visibility !== 'hidden' && Number(style.opacity) !== 0 && rect.width > 0 && rect.height > 0;
  };
  const describe = (element, styles = []) => {
    const rect = element.getBoundingClientRect();
    const rawText = String(element.innerText || element.getAttribute('aria-label') || element.textContent || '');
    const out = {
      selector: selectorFor(element), tag: element.tagName.toLowerCase(),
      id: element.id || undefined, role: element.getAttribute('role') || undefined,
      type: element.getAttribute('type') || undefined, name: element.getAttribute('name') || undefined,
      text: clip(rawText, 500).trim(), text_truncated: rawText.length > 500,
      visible: visible(element), disabled: 'disabled' in element ? !!element.disabled : undefined,
      rect: {x: Math.round(rect.x), y: Math.round(rect.y), width: Math.round(rect.width), height: Math.round(rect.height)},
    };
    if ('value' in element) {
      if (element.type === 'password') {
        out.value = '[redacted]';
      } else {
        const rawValue = String(element.value ?? '');
        out.value = clip(rawValue, 1000);
        out.value_truncated = rawValue.length > 1000;
      }
    }
    if ('checked' in element) out.checked = !!element.checked;
    if (styles.length) {
      const computed = getComputedStyle(element);
      out.styles = {};
      styles.slice(0, 20).forEach(name => { out.styles[name] = computed.getPropertyValue(name); });
    }
    Object.keys(out).forEach(key => out[key] === undefined && delete out[key]);
    return out;
  };
  const query = (selector, requireUnique = false) => {
    if (!selector) return document.body || document.documentElement;
    let matches;
    try { matches = document.querySelectorAll(String(selector)); }
    catch (_) { throw new Error(`Invalid CSS selector: ${selector}`); }
    if (requireUnique && matches.length > 1) {
      throw new Error(`Ambiguous selector matches ${matches.length} elements: ${selector}`);
    }
    const element = matches[0];
    if (!element) throw new Error(`No element matches selector: ${selector}`);
    return element;
  };
  const setValue = (element, value) => {
    const proto = element instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype
      : element instanceof HTMLInputElement ? HTMLInputElement.prototype : null;
    const setter = proto && Object.getOwnPropertyDescriptor(proto, 'value')?.set;
    if (setter) setter.call(element, value); else element.value = value;
  };
  const inspect = args => {
    if (args.query_all) {
      const selector = String(args.selector || '');
      if (!selector) throw new Error('app.inspect query_all requires args.selector');
      let elements;
      try { elements = document.querySelectorAll(selector); }
      catch (_) { throw new Error(`Invalid CSS selector: ${selector}`); }
      const limit = Math.max(1, Math.min(50, Number(args.limit) || 20));
      const styles = Array.isArray(args.styles) ? args.styles.map(String) : [];
      const matches = [...elements].slice(0, limit).map(element => describe(element, styles));
      return {
        title: document.title,
        url: location.pathname + location.search + location.hash,
        selector,
        count: elements.length,
        matches,
        truncated: elements.length > limit,
        fields_truncated: matches.some(element => element.text_truncated || element.value_truncated),
      };
    }
    const root = query(args.selector, !!args.require_unique);
    const interactiveSelector = 'a[href],button,input,select,textarea,[contenteditable="true"],[role="button"],[role="link"],[tabindex]';
    const allInteractive = [...root.querySelectorAll(interactiveSelector)];
    const interactive = allInteractive.slice(0, 120).map(element => describe(element));
    const target = describe(root, Array.isArray(args.styles) ? args.styles.map(String) : []);
    const result = {
      title: document.title,
      url: location.pathname + location.search + location.hash,
      ready_state: document.readyState,
      viewport: {width: innerWidth, height: innerHeight, scroll_x: scrollX, scroll_y: scrollY},
      target,
      text: clip(root.innerText || root.textContent || '', 24000).trim(),
      interactive,
      interactive_truncated: allInteractive.length > interactive.length,
      fields_truncated: target.text_truncated || target.value_truncated ||
        interactive.some(element => element.text_truncated || element.value_truncated),
      console_errors: consoleLog.filter(entry => entry.level === 'error').slice(-20),
    };
    if (args.include_html) result.html = clip(root.outerHTML || '', 64000);
    return result;
  };
  const waitFor = async args => {
    const timeout = Math.max(100, Math.min(30000, Number(args.timeout_ms) || 5000));
    const state = String(args.state || 'visible');
    const selector = String(args.selector || '');
    if (!selector) throw new Error('app.wait requires args.selector');
    const expected = args.text == null ? null : String(args.text);
    const started = Date.now();
    while (Date.now() - started <= timeout) {
      let element = null;
      try {
        const matches = document.querySelectorAll(selector);
        if (args.require_unique && matches.length > 1) {
          throw new Error(`Ambiguous selector matches ${matches.length} elements: ${selector}`);
        }
        element = matches[0];
      } catch (error) {
        if (error?.name === 'SyntaxError') throw new Error(`Invalid CSS selector: ${selector}`);
        throw error;
      }
      const attached = !!element;
      const shown = attached && visible(element);
      const textMatches = expected == null || (attached && (element.innerText || element.textContent || '').includes(expected));
      const matched = state === 'attached' ? attached && textMatches
        : state === 'detached' ? !attached
        : state === 'hidden' ? (!attached || !shown)
        : shown && textMatches;
      if (matched) return {matched: true, state, elapsed_ms: Date.now() - started, element: element ? describe(element) : null};
      await new Promise(resolve => setTimeout(resolve, 100));
    }
    throw new Error(`Timed out waiting for ${selector} to become ${state}`);
  };
  const execute = async (tool, args = {}) => {
    if (tool === 'app.inspect') return inspect(args);
    if (tool === 'app.network') {
      const tail = Math.max(1, Math.min(500, Number(args.tail) || 100));
      return {entries: performance.getEntriesByType('resource').slice(-tail).map(entry => ({
        name: clip(entry.name, 2000), type: entry.initiatorType || 'resource',
        start_ms: Math.round(entry.startTime * 100) / 100, duration_ms: Math.round(entry.duration * 100) / 100,
        transfer_size: entry.transferSize || 0, encoded_size: entry.encodedBodySize || 0,
        decoded_size: entry.decodedBodySize || 0, response_status: entry.responseStatus || undefined,
      }))};
    }
    if (tool === 'app.wait') return waitFor(args);
    if (tool === 'app.run_script') {
      const script = String(args.script || '');
      if (!script.trim()) throw new Error('app.run_script requires args.script');
      if (script.length > 8000) throw new Error('Debug script exceeds 8000 characters');
      const timeout = Math.max(100, Math.min(10000, Number(args.timeout_ms) || 3000));
      const fn = Function(`"use strict"; return (async function () {\n${script}\n}).call(this);`);
      let timer;
      try {
        const value = await Promise.race([
          fn.call(window),
          new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(`Script timed out after ${timeout}ms`)), timeout); }),
        ]);
        return {value: encode(value)};
      } finally { clearTimeout(timer); }
    }
    const element = args.selector ? query(args.selector, !!args.require_unique) : (document.activeElement || document.body);
    if (tool === 'app.click') {
      element.scrollIntoView({block: 'center', inline: 'center'}); element.focus?.(); element.click();
    } else if (tool === 'app.type') {
      element.focus?.();
      const text = String(args.text ?? '');
      if (element.isContentEditable) element.textContent = args.clear === false ? `${element.textContent || ''}${text}` : text;
      else if ('value' in element) setValue(element, args.clear === false ? `${element.value || ''}${text}` : text);
      else throw new Error('Target element has no editable value');
      element.dispatchEvent(new Event('input', {bubbles: true, composed: true}));
      element.dispatchEvent(new Event('change', {bubbles: true, composed: true}));
    } else if (tool === 'app.select') {
      if (!(element instanceof HTMLSelectElement)) throw new Error('Target element is not a select');
      setValue(element, String(args.value ?? ''));
      element.dispatchEvent(new Event('input', {bubbles: true})); element.dispatchEvent(new Event('change', {bubbles: true}));
    } else if (tool === 'app.key') {
      const init = {key: String(args.key || ''), code: String(args.code || ''), bubbles: true, cancelable: true,
        ctrlKey: !!args.ctrl, altKey: !!args.alt, shiftKey: !!args.shift, metaKey: !!args.meta};
      element.dispatchEvent(new KeyboardEvent('keydown', init)); element.dispatchEvent(new KeyboardEvent('keyup', init));
    } else if (tool === 'app.scroll') {
      if (args.selector) element.scrollIntoView({block: args.block || 'center', inline: 'nearest'});
      else scrollTo({left: Number(args.x) || 0, top: Number(args.y) || 0, behavior: 'instant'});
      return args.selector ? {ok: true, element: describe(element)} : {ok: true, scroll_x: scrollX, scroll_y: scrollY};
    } else {
      throw new Error(`Unsupported browser debug tool: ${tool}`);
    }
    return {ok: true, element: describe(element)};
  };

  addEventListener('message', event => {
    if (!event.isTrusted || event.source !== parent || event.origin === 'null') return;
    const message = event.data;
    if (!message || message.type !== 'multidex:debug:request' ||
        typeof message.id !== 'string' || message.id.length > 128) return;
    void execute(String(message.tool || ''), message.args || {}).then(
      result => send({type: 'multidex:debug:response', id: message.id, ok: true, result}),
      error => send({type: 'multidex:debug:response', id: message.id, ok: false, error: clip(error?.message || error, 2000)}),
    );
  });
  send({ level: 'debug', values: ['Multidex runtime debug bridge attached'], time: new Date().toISOString(), bridge: true });
})();
