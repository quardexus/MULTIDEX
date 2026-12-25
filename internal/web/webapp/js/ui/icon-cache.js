// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Module icons are small signed SVG assets, but dynamic shell responses use
// no-store. Keep the last verified bytes in the shell's localStorage so every
// reload can paint synchronously, and read them again only for another package.
// Fresh bytes are hashed off the render path and replace the cached data URL
// only when icon.svg really changed.

const STORAGE_KEY = 'multidex.module-icons.v1';
const CACHE_SCHEMA = 1;
const MAX_ICON_BYTES = 64 * 1024;
const MAX_CACHE_ENTRIES = 96;
const MAX_CACHE_CHARS = 1_500_000;
const RETRY_DELAY_MS = 1500;
const PERSIST_DELAY_MS = 75;
const READ_TIMEOUT_MS = 20_000;
// A browser keeps six connections to the host. The icons of forty modules asked
// for at once held up everything else the window needed.
const MAX_READS = 1;
let reads = 0;
const waitingReads = [];
// "version:digest" names the exact package; a bare version may be rebuilt.
const exactStamp = /:[a-f0-9]{32,}$/i;
const iconNamePattern = /^[a-z0-9-]+$/;
const iconDataPrefix = 'data:image/svg+xml;base64,';

const iconCache = loadIconCache();
// Plain HTTP shells may lack Web Crypto. They can still render fetched icons
// without replacing a previously hashed persistent entry with unverified data.
const volatileIcons = new Map();
const validatedVersions = new Map();
const refreshGenerations = new Map();
const refreshes = new Map();
const retryAfter = new Map();
let persistenceQueued = false;
for (const [name, entry] of iconCache) {
  if (exactStamp.test(entry.version || '')) validatedVersions.set(name, entry.version);
}

function storage() {
  try {
    return globalThis.localStorage || null;
  } catch (_) {
    return null;
  }
}

function safeIconName(name) {
  const value = String(name || '');
  return iconNamePattern.test(value) ? value : 'unknown';
}

function readCacheEntry(entry) {
  if (!entry || typeof entry !== 'object') return null;
  if (!/^[a-f0-9]{64}$/.test(String(entry?.digest || ''))
    || typeof entry?.data !== 'string'
    || !entry.data.startsWith(iconDataPrefix)
    || entry.data.length > Math.ceil(MAX_ICON_BYTES * 4 / 3) + 64
    || !Number.isFinite(entry.updated)) return null;
  const encoded = entry.data.slice(iconDataPrefix.length);
  if (!encoded || encoded.length % 4 !== 0 || !/^[A-Za-z0-9+/]*={0,2}$/.test(encoded)) return null;
  try {
    const decoded = globalThis.atob(encoded);
    if (!decoded.length || decoded.length > MAX_ICON_BYTES || !decoded.slice(0, 2048).toLowerCase().includes('<svg')) return null;
    const bytes = Uint8Array.from(decoded, value => value.charCodeAt(0));
    // Recompute from bytes: older schema-1 entries have no rendering mode,
    // and a persisted hint must not flatten detailed artwork to a silhouette.
    return {...entry, mode: iconRenderingMode(bytes)};
  } catch (_) {
    return null;
  }
}

function loadIconCache() {
  const result = new Map();
  const store = storage();
  if (!store) return result;
  try {
    const raw = store.getItem(STORAGE_KEY) || '';
    if (!raw || raw.length > MAX_CACHE_CHARS) return result;
    const parsed = JSON.parse(raw);
    if (!parsed || parsed.schema !== CACHE_SCHEMA || !parsed.icons || typeof parsed.icons !== 'object') {
      return result;
    }
    const entries = Object.entries(parsed.icons);
    if (entries.length > MAX_CACHE_ENTRIES) return result;
    for (const [name, entry] of entries) {
      const cached = iconNamePattern.test(name) && readCacheEntry(entry);
      if (cached) result.set(name, cached);
    }
  } catch (_) {
    // A corrupt or unavailable cache must never delay the Library.
  }
  return result;
}

function persistIconCache() {
  const store = storage();
  if (!store) return;
  const ordered = [...iconCache.entries()]
    .sort((a, b) => b[1].updated - a[1].updated)
    .slice(0, MAX_CACHE_ENTRIES);
  let raw = '';
  while (ordered.length) {
    raw = JSON.stringify({ schema: CACHE_SCHEMA, icons: Object.fromEntries(ordered) });
    if (raw.length <= MAX_CACHE_CHARS) break;
    ordered.pop();
  }
  try {
    store.setItem(STORAGE_KEY, raw || JSON.stringify({ schema: CACHE_SCHEMA, icons: {} }));
    const retained = new Set(ordered.map(([name]) => name));
    for (const name of iconCache.keys()) {
      if (!retained.has(name)) iconCache.delete(name);
    }
  } catch (_) {
    // Quota/private-mode failures leave the in-memory copy usable this run.
  }
}

function scheduleIconCachePersistence() {
  if (persistenceQueued) return;
  persistenceQueued = true;
  globalThis.setTimeout(() => {
    persistenceQueued = false;
    persistIconCache();
  }, PERSIST_DELAY_MS);
}

function iconResourceURL(name, version) {
  const query = version ? `?v=${encodeURIComponent(String(version))}` : '';
  return `/modules/${encodeURIComponent(name)}/icon.svg${query}`;
}

function queueRefresh(name, version) {
  const enqueue = globalThis.queueMicrotask || (callback => Promise.resolve().then(callback));
  enqueue(() => {
    void revalidateModuleIcon(name, version);
  });
}

function bytesToBase64(bytes) {
  let binary = '';
  for (let offset = 0; offset < bytes.length; offset += 0x8000) {
    binary += String.fromCharCode(...bytes.subarray(offset, offset + 0x8000));
  }
  return globalThis.btoa(binary);
}

function bytesLookLikeSVG(bytes) {
  const head = bytes.subarray(0, Math.min(bytes.length, 2048));
  return String.fromCharCode(...head).toLowerCase().includes('<svg');
}

// Inspect an inert XML document; never insert the SVG into the shell DOM.
// A mask preserves the silhouette of simple monochrome theme icons. Complex
// paint or a background with foreground details needs luminance as well as
// alpha. CSS renders both in the host color without rewriting signed bytes.
function iconRenderingMode(bytes) {
  try {
    if (!globalThis.DOMParser) return 'image';
    const source = new TextDecoder('utf-8', {fatal: true}).decode(bytes);
    const parsed = new DOMParser().parseFromString(source, 'image/svg+xml');
    const root = parsed.documentElement;
    if (root?.localName !== 'svg' || parsed.getElementsByTagName('parsererror').length) return 'image';
    const nodes = [root, ...root.getElementsByTagName('*')];
    if (nodes.length > 512) return 'image';
    const complex = new Set(['linearGradient', 'radialGradient', 'pattern', 'image', 'filter', 'foreignObject', 'style', 'mask', 'use', 'text', 'textPath']);
    const shapes = new Set(['path', 'rect', 'circle', 'ellipse', 'line', 'polyline', 'polygon']);
    const declared = (node, name) => node.style?.getPropertyValue(name) || node.getAttribute(name);
    const inherited = (node, name, fallback) => {
      for (let parent = node; parent; parent = parent.parentElement) {
        const value = declared(parent, name)?.trim().toLowerCase();
        if (value && !['inherit', 'unset'].includes(value)) return value;
      }
      return fallback;
    };
    const hidden = node => {
      for (let parent = node; parent; parent = parent.parentElement) {
        if (['defs', 'symbol', 'clipPath'].includes(parent.localName) || declared(parent, 'display') === 'none') return true;
      }
      return inherited(node, 'visibility', '') === 'hidden';
    };
    const colors = new Set(), drawn = [];
    for (const node of nodes) {
      if (complex.has(node.localName) || declared(node, 'filter') && declared(node, 'filter') !== 'none') return 'image';
      if (!shapes.has(node.localName) || hidden(node)) continue;
      const fill = node.localName === 'line' ? 'none' : inherited(node, 'fill', 'black');
      const stroke = inherited(node, 'stroke', 'none');
      for (const paint of [fill, stroke]) {
        if (paint === 'none' || paint === 'transparent') continue;
        if (/url\(|var\(|context-/.test(paint)) return 'image';
        const normalized = /^(#000(?:000)?|rgb\(0[, ]+0[, ]+0\))$/.test(paint) ? 'black'
          : /^(#fff(?:fff)?|rgb\(255[, ]+255[, ]+255\))$/.test(paint) ? 'white' : paint;
        colors.add(normalized);
      }
      if (fill !== 'none' || stroke !== 'none') drawn.push({node, fill});
      if (colors.size > 1) return 'image';
    }
    const box = (root.getAttribute('viewBox') || '').trim().split(/[\s,]+/).map(Number);
    const [x, y, width, height] = box.length === 4 && box.every(Number.isFinite) ? box
      : [0, 0, parseFloat(root.getAttribute('width')), parseFloat(root.getAttribute('height'))];
    if (drawn.length > 1 && width > 0 && height > 0) {
      for (const {node, fill} of drawn) {
        if (node.localName !== 'rect' || fill === 'none' || fill === 'transparent' || Number(inherited(node, 'fill-opacity', '1')) < 1) continue;
        let opaque = true;
        for (let parent = node; parent; parent = parent.parentElement) if (Number(declared(parent, 'opacity') || '1') < 1) opaque = false;
        const wide = node.getAttribute('width'), high = node.getAttribute('height');
        if (opaque && parseFloat(node.getAttribute('x') || '0') <= x && parseFloat(node.getAttribute('y') || '0') <= y
          && (wide === '100%' || parseFloat(wide) >= width) && (high === '100%' || parseFloat(high) >= height)) return 'image';
      }
    }
    return 'mask';
  } catch (_) {
    // Preserve details when the parser cannot classify an asset.
    return 'image';
  }
}

function trimMemoryCache(cache = iconCache) {
  if (cache.size <= MAX_CACHE_ENTRIES) return;
  const keep = new Set([...cache.entries()]
    .sort((a, b) => b[1].updated - a[1].updated)
    .slice(0, MAX_CACHE_ENTRIES)
    .map(([name]) => name));
  for (const name of cache.keys()) {
    if (!keep.has(name)) cache.delete(name);
  }
}

function takeRead(urgent) {
  if (urgent || reads < MAX_READS) { reads++; return null; }
  return new Promise(resolve => waitingReads.push(resolve));
}

function endRead() {
  const next = waitingReads.shift();
  if (next) next(); else reads--;
}

async function sha256Hex(bytes) {
  const subtle = globalThis.crypto?.subtle;
  if (!subtle) throw new Error('Web Crypto is unavailable');
  const digest = new Uint8Array(await subtle.digest('SHA-256', bytes));
  return [...digest].map(value => value.toString(16).padStart(2, '0')).join('');
}

function paintCachedIcon(name, data, mode) {
  const doc = globalThis.document;
  if (!doc?.querySelectorAll) return;
  const value = `url("${data}")`;
  doc.querySelectorAll(`[data-module-icon="${name}"]`).forEach(element => {
    const image = mode === 'image';
    element.classList.toggle('app-icon-custom--image', image);
    element.style.setProperty('--app-icon-source', value);
  });
}

export function moduleIconMarkup(name, version) {
  const safeName = safeIconName(name);
  const cached = volatileIcons.get(safeName) || iconCache.get(safeName);
  const source = cached?.data || iconResourceURL(safeName, version);
  const image = !cached || cached.mode === 'image';
  queueRefresh(safeName, version);
  const style = `--app-icon-source: url('${source}');`;
  return `<div class="app-icon-custom${image ? ' app-icon-custom--image' : ''}" data-module-icon="${safeName}" style="${style}"></div>`;
}

export function revalidateModuleIcon(name, version, options = {}) {
  const safeName = safeIconName(name);
  const hasVersion = version !== undefined && version !== null && String(version) !== '';
  const versionKey = hasVersion ? String(version) : '';
  const force = options.force === true;
  const now = Date.now();
  const pending = refreshes.get(safeName);
  if (!force && pending && (!hasVersion || pending.version === versionKey)) return pending.request;
  if (!force && !pending) {
    if (validatedVersions.get(safeName) === versionKey) return Promise.resolve(false);
    if (!hasVersion && validatedVersions.has(safeName)) return Promise.resolve(false);
    const retry = retryAfter.get(safeName);
    if (retry?.version === versionKey && retry.until > now) return Promise.resolve(false);
  }

  // A newer accepted package stamp supersedes an older read just like an
  // explicit install refresh. Repeated renders of the same stamp still share
  // one request, and a late old response cannot paint over the new package.
  const generation = (refreshGenerations.get(safeName) || 0) + (force || pending ? 1 : 0);
  refreshGenerations.set(safeName, generation);
  const request = (async () => {
    const turn = takeRead(force || !!pending);
    if (turn) await turn;
    let bytes;
    try {
      if (refreshGenerations.get(safeName) !== generation) return false;
      const response = await globalThis.fetch(iconResourceURL(safeName, version), {
        cache: 'no-store',
        credentials: 'same-origin',
        headers: { Accept: 'image/svg+xml' },
        priority: 'low',
        signal: globalThis.AbortSignal?.timeout?.(READ_TIMEOUT_MS),
      });
      if (!response.ok) throw new Error(`icon request failed (${response.status})`);
      const type = String(response.headers?.get?.('Content-Type') || '').toLowerCase();
      if (!type.includes('image/svg+xml')) throw new Error('module icon is not SVG');
      const declared = Number(response.headers?.get?.('Content-Length') || 0);
      if (declared > MAX_ICON_BYTES) throw new Error('module icon exceeds cache limit');
      bytes = new Uint8Array(await response.arrayBuffer());
    } finally { endRead(); }
    if (!bytes.length || bytes.length > MAX_ICON_BYTES) throw new Error('module icon exceeds cache limit');
    if (!bytesLookLikeSVG(bytes)) throw new Error('module icon payload is not SVG');
    if (refreshGenerations.get(safeName) !== generation) return false;
    const data = `${iconDataPrefix}${bytesToBase64(bytes)}`;
    const mode = iconRenderingMode(bytes);
    if (!globalThis.crypto?.subtle) {
      const current = volatileIcons.get(safeName) || iconCache.get(safeName);
      volatileIcons.set(safeName, {data, mode, updated: Date.now()});
      trimMemoryCache(volatileIcons);
      paintCachedIcon(safeName, data, mode);
      validatedVersions.set(safeName, versionKey);
      retryAfter.delete(safeName);
      return current?.data !== data;
    }
    const digest = await sha256Hex(bytes);
    if (refreshGenerations.get(safeName) !== generation) return false;
    const current = iconCache.get(safeName);
    volatileIcons.delete(safeName);
    if (!current || current.digest !== digest || current.data !== data) {
      iconCache.set(safeName, { digest, data, mode, version: versionKey, updated: Date.now() });
      trimMemoryCache();
      paintCachedIcon(safeName, data, mode);
      scheduleIconCachePersistence();
      validatedVersions.set(safeName, versionKey);
      retryAfter.delete(safeName);
      return true;
    }
    current.mode = mode;
    if (current.version !== versionKey) { current.version = versionKey; scheduleIconCachePersistence(); }
    paintCachedIcon(safeName, current.data, mode);
    validatedVersions.set(safeName, versionKey);
    retryAfter.delete(safeName);
    return false;
  })().catch(() => {
    if (refreshGenerations.get(safeName) === generation) {
      retryAfter.set(safeName, {version: versionKey, until: Date.now() + RETRY_DELAY_MS});
    }
    return false;
  }).finally(() => {
    if (refreshes.get(safeName)?.request === request) refreshes.delete(safeName);
  });
  refreshes.set(safeName, {version: versionKey, request});
  return request;
}

export function forgetModuleIcon(name) {
  const safeName = safeIconName(name);
  refreshGenerations.set(safeName, (refreshGenerations.get(safeName) || 0) + 1);
  validatedVersions.delete(safeName);
  retryAfter.delete(safeName);
  refreshes.delete(safeName);
  volatileIcons.delete(safeName);
  if (iconCache.delete(safeName)) scheduleIconCachePersistence();
}

export function retainModuleIcons(names) {
  const keep = new Set((names || []).map(safeIconName));
  const known = new Set([
    ...iconCache.keys(),
    ...volatileIcons.keys(),
    ...refreshGenerations.keys(),
    ...validatedVersions.keys(),
    ...refreshes.keys(),
    ...retryAfter.keys(),
  ]);
  let changed = false;
  for (const name of known) {
    if (!keep.has(name)) {
      refreshGenerations.set(name, (refreshGenerations.get(name) || 0) + 1);
      validatedVersions.delete(name);
      retryAfter.delete(name);
      refreshes.delete(name);
      volatileIcons.delete(name);
      if (iconCache.delete(name)) changed = true;
    }
  }
  if (changed) scheduleIconCachePersistence();
}
