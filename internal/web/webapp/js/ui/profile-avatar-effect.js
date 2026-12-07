// SPDX-License-Identifier: BSD-3-Clause
// Quardexus title effects. The markup, CSS and animation of every effect are
// built into Multidex (here and in profile-dialog.css). IAM/Playcore send only
// a style contract: which built-in templates to use and named values for them,
// each a hex color or a number with a unit. A value becomes a CSS custom
// property (--title-<name>) and nothing else, so it cannot carry markup, CSS
// rules, a URL or script. The Go cache checks the same contract
// (profile_style_cache.go).

const STYLE_FORMAT = 'mdx-title-style/1';
const FRAMES = new Set(['orbit', 'sovereign', 'tidal']);
const BACKS = new Set(['binary_rain', 'tidal_wave']);
const SVG_NS = 'http://www.w3.org/2000/svg';
const NAME_RE = /^[a-z][a-z0-9-]{0,47}$/;
const VALUE_RE = /^(?:#(?:[0-9a-f]{3}|[0-9a-f]{4}|[0-9a-f]{6}|[0-9a-f]{8})|-?(?:[0-9]{1,6}(?:\.[0-9]{1,4})?|\.[0-9]{1,4})(?:px|em|%|s|ms|deg)?)$/;
const MAX_VALUES = 96;
const MAX_VALUE_LENGTH = 32;
const LAYER_CLASS = 'mdx-profile-avatar-layer';
const HEX_COLOR_RE = /^#(?:[0-9a-f]{3}|[0-9a-f]{6}|[0-9a-f]{8})$/i;

const docSeeds = new WeakMap();
const observedDocs = new WeakSet();
const appliedValues = new WeakMap();
let tidalGradientSeq = 0;

function documentSeed(doc) {
  let seed = docSeeds.get(doc);
  if (seed) return seed;
  const buf = new Uint32Array(1);
  if (globalThis.crypto?.getRandomValues) {
    globalThis.crypto.getRandomValues(buf);
  } else {
    buf[0] = Math.floor(Math.random() * 0xffffffff) >>> 0;
  }
  seed = buf[0] || 0x9e3779b9;
  docSeeds.set(doc, seed);
  return seed;
}

function normalizedTheme(doc) {
  const raw = String(doc?.documentElement?.dataset?.mdxTheme || 'quardex');
  return raw === 'light' || raw === 'dark' ? raw : 'quardex';
}

function frameSize(frame) {
  return frame.classList.contains('brand-profile-box') ? 32 : 44;
}

// The style when it is exactly the contract, or null: then nothing is drawn.
export function normalizeTitleStyle(style) {
  if (!style || typeof style !== 'object' || style.format !== STYLE_FORMAT) return null;
  const frame = style.frame ?? '';
  const back = style.back ?? '';
  if ((frame !== '' && !FRAMES.has(frame)) || (back !== '' && !BACKS.has(back)) || (frame === '' && back === '')) return null;
  // Playcore (PHP) sends an empty list as []: no values.
  const raw = Array.isArray(style.values) && style.values.length === 0 ? {} : (style.values ?? {});
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const entries = Object.entries(raw);
  if (entries.length > MAX_VALUES) return null;
  const values = new Map();
  for (const [name, value] of entries) {
    if (!NAME_RE.test(name) || typeof value !== 'string' || value.length > MAX_VALUE_LENGTH || !VALUE_RE.test(value)) return null;
    values.set(name, value);
  }
  return { frame, back, values };
}

function number(values, name, fallback, { min, max }) {
  const parsed = Number.parseFloat(values.get(name) ?? '');
  return Number.isFinite(parsed) ? Math.min(max, Math.max(min, parsed)) : fallback;
}

// The binary rain: columns of 0/1 digits from the document's seed, so both
// avatar sizes in one window show the same pattern. Each column has one spark
// digit whose fade lasts three seconds of its period.
function rainMarkup(doc, values) {
  const rain = doc.createElement('span');
  rain.className = 'mdx-profile-binary-rain';
  let seed = documentSeed(doc) >>> 0;
  const rand = () => {
    seed = (seed + 0x6d2b79f5) >>> 0;
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
  const columns = Math.round(number(values, 'rain-columns', 5, { min: 1, max: 9 }));
  const fall = number(values, 'rain-fall-period', 5.2, { min: 1, max: 60 });
  for (let column = 0; column < columns; column++) {
    const stream = doc.createElement('span');
    stream.className = 'mdx-profile-binary-stream';
    const bits = column % 2 ? '10110010' : '01001101';
    const colors = Array.from(bits, () => (rand() < 0.5 ? 'gold' : 'red'));
    const sparkIndex = Math.floor(rand() * bits.length);
    const sparkPeriod = 4 + rand() * 4;
    const sparkPhase = -rand() * sparkPeriod;
    for (let repeat = 0; repeat < 2; repeat++) {
      Array.from(bits).forEach((bit, index) => {
        const digit = doc.createElement('span');
        digit.className = 'mdx-profile-binary-digit';
        digit.textContent = bit;
        digit.dataset.color = colors[index];
        if (index === sparkIndex) {
          digit.dataset.spark = 'true';
          digit.style.setProperty('--mdx-profile-spark-period', `${sparkPeriod}s`);
          digit.style.setProperty('--mdx-profile-spark-phase', `${sparkPhase}s`);
          digit.style.setProperty('--mdx-profile-spark-fade-stop', `${300 / sparkPeriod}%`);
        }
        stream.append(digit);
      });
    }
    stream.style.left = `${(100 / columns) * (column + 0.25)}%`;
    stream.style.setProperty('--mdx-profile-fall-period', `${fall + column * 0.45}s`);
    stream.style.setProperty('--mdx-profile-fall-phase', `${-1.1 - column * 0.93}s`);
    rain.append(stream);
  }
  return rain;
}

function svgNode(doc, tag, attrs = {}) {
  const node = doc.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs)) {
    node.setAttribute(k, String(v));
  }
  return node;
}

// Liquid wave canvas with two seamless C1-continuous SVG strips and a bounded
// vertical surge (tide-rise 0%..45%; 0% keeps only the calm horizontal flow).
function tidalWaveMarkup(doc, values) {
  const canvas = doc.createElement('span');
  canvas.className = 'mdx-tidal-canvas';
  const rise = number(values, 'tide-rise', 0, { min: 0, max: 45 });
  canvas.style.setProperty('--mdx-tidal-rise', `${rise}%`);
  if (rise <= 0) canvas.dataset.tideCalm = 'true';

  const uid = ++tidalGradientSeq;
  const farGradId = `mdx-tide-far-${uid}`;
  const nearGradId = `mdx-tide-near-${uid}`;

  const farPath = 'M 0 8 C 14 11.8, 26 11.8, 40 8 C 54 4.2, 66 4.2, 80 8 C 94 11.8, 106 11.8, 120 8 C 134 4.2, 146 4.2, 160 8';
  const nearPath = 'M 0 8 C 14 3.2, 26 3.2, 40 8 C 54 12.8, 66 12.8, 80 8 C 94 3.2, 106 3.2, 120 8 C 134 12.8, 146 12.8, 160 8';

  const makeStrip = (variant, gradId, stops, crestPath, crestStroke, crestWidth) => {
    const surge = doc.createElement('span');
    surge.className = `mdx-tidal-surge mdx-tidal-surge--${variant}`;
    const svg = svgNode(doc, 'svg', {
      class: `mdx-tidal-strip mdx-tidal-strip--${variant}`,
      viewBox: '0 0 160 80',
      preserveAspectRatio: 'none',
      'aria-hidden': 'true',
    });
    const defs = svgNode(doc, 'defs');
    const grad = svgNode(doc, 'linearGradient', { id: gradId, x1: '0', y1: '0', x2: '0', y2: '1' });
    for (const [offset, color] of stops) {
      grad.append(svgNode(doc, 'stop', { offset, 'stop-color': color }));
    }
    defs.append(grad);
    svg.append(defs);
    svg.append(svgNode(doc, 'path', { d: `${crestPath} L 160 80 L 0 80 Z`, fill: `url(#${gradId})` }));
    svg.append(svgNode(doc, 'path', { d: crestPath, fill: 'none', stroke: crestStroke, 'stroke-width': crestWidth }));
    surge.append(svg);
    return surge;
  };

  canvas.append(
    makeStrip(
      'far',
      farGradId,
      [['0%', 'var(--tide-water-far-top)'], ['45%', 'var(--tide-water-far-bot)'], ['100%', 'var(--tide-water-far-bot)']],
      farPath,
      'var(--tide-crest-far)',
      '0.95',
    ),
    makeStrip(
      'near',
      nearGradId,
      [
        ['0%', 'var(--tide-water-near-top)'],
        ['22%', 'var(--tide-water-near-mid)'],
        ['56%', 'var(--tide-water-near-bot)'],
        ['100%', 'var(--tide-water-near-bot)'],
      ],
      nearPath,
      'var(--tide-crest-stroke)',
      '1.15',
    ),
  );
  return canvas;
}

function createLayer(doc, { layer, kind, values, size, theme, hash }) {
  const host = doc.createElement('span');
  host.className = `${LAYER_CLASS} ${LAYER_CLASS}--${layer}`;
  host.setAttribute('aria-hidden', 'true');
  host.inert = true;
  host.setAttribute('inert', '');
  host.dataset.avatarLayer = layer;
  host.dataset.avatarHash = hash;
  host.dataset.avatarSize = String(size);
  host.dataset.mdxTheme = theme;
  if (layer === 'front') {
    host.dataset.frame = kind;
    const frameNode = doc.createElement('span');
    frameNode.className = 'avatar-frame';
    host.append(frameNode);
  } else {
    host.dataset.back = kind;
    const backNode = doc.createElement('span');
    backNode.className = 'avatar-back';
    backNode.append(kind === 'tidal_wave' ? tidalWaveMarkup(doc, values) : rainMarkup(doc, values));
    host.append(backNode);
  }
  return host;
}

function syncDocumentThemes(doc) {
  const theme = normalizedTheme(doc);
  for (const host of doc.querySelectorAll(`.${LAYER_CLASS}`)) {
    if (host.dataset.mdxTheme !== theme) host.dataset.mdxTheme = theme;
  }
}

function ensureThemeObserver(doc) {
  if (!doc || observedDocs.has(doc)) return;
  observedDocs.add(doc);
  const Observer = doc.defaultView?.MutationObserver || globalThis.MutationObserver;
  if (Observer && doc.documentElement) {
    new Observer(() => syncDocumentThemes(doc)).observe(doc.documentElement, {
      attributes: true,
      attributeFilter: ['data-mdx-theme'],
    });
  }
  doc.addEventListener('mdx:theme-changed', () => syncDocumentThemes(doc));
}

// The values become --title-<name> on the avatar; a value no longer sent is removed.
function setStyleProperty(node, prop, value) {
  if (value) {
    if (node.style.getPropertyValue(prop) !== value) node.style.setProperty(prop, value);
  } else if (node.style.getPropertyValue(prop) !== '') {
    node.style.removeProperty(prop);
  }
}

function applyValues(frame, values) {
  const previous = appliedValues.get(frame) || new Set();
  for (const name of previous) {
    if (!values.has(name)) setStyleProperty(frame, `--title-${name}`, '');
  }
  for (const [name, value] of values) {
    setStyleProperty(frame, `--title-${name}`, value);
  }
  appliedValues.set(frame, new Set(values.keys()));
}

function sanitizeHexColor(value) {
  if (typeof value !== 'string') return '';
  const trimmed = value.trim().toLowerCase();
  return HEX_COLOR_RE.test(trimmed) ? trimmed : '';
}

export function applySwatchStyle(el, swatch) {
  if (!el) return el;
  const color = sanitizeHexColor(swatch?.color);
  const lightColor = sanitizeHexColor(swatch?.light_color);
  const borderBottom = sanitizeHexColor(swatch?.border_bottom);
  const glow = sanitizeHexColor(swatch?.glow);
  if (!color && !lightColor) {
    delete el.dataset.swatch;
    el.style.removeProperty('--mdx-swatch-color');
    el.style.removeProperty('--mdx-swatch-light-color');
    el.style.removeProperty('--mdx-swatch-border-bottom');
    el.style.removeProperty('--mdx-swatch-glow');
    return el;
  }
  el.dataset.swatch = 'true';
  if (color) el.style.setProperty('--mdx-swatch-color', color);
  else el.style.removeProperty('--mdx-swatch-color');
  if (lightColor) el.style.setProperty('--mdx-swatch-light-color', lightColor);
  else el.style.removeProperty('--mdx-swatch-light-color');
  if (borderBottom) el.style.setProperty('--mdx-swatch-border-bottom', borderBottom);
  else el.style.removeProperty('--mdx-swatch-border-bottom');
  if (glow) el.style.setProperty('--mdx-swatch-glow', glow);
  else el.style.removeProperty('--mdx-swatch-glow');
  return el;
}

function clearAvatarLayers(frame) {
  for (const child of Array.from(frame.children)) {
    if (child.classList.contains(LAYER_CLASS)) child.remove();
  }
  applyValues(frame, new Map());
  delete frame.dataset.profileStyled;
  delete frame.dataset.profilePackageHash;
  delete frame.dataset.avatarBack;
  frame.style.removeProperty('--profile-frame-color');
  frame.style.removeProperty('--profile-frame-color-light');
}

// Mounts or reuses the active title's effect layers. A profile refresh with the
// same package_hash keeps them, so animations do not restart. Clearing the
// title, revoking access or signing out removes them at once. A style outside
// the contract draws nothing.
export function syncProfileAvatarEffect(frame, activePackage, swatch = null) {
  if (!frame) return frame;
  const hash = typeof activePackage?.package_hash === 'string' ? activePackage.package_hash : '';
  const style = hash ? normalizeTitleStyle(activePackage?.style) : null;
  if (!style) {
    clearAvatarLayers(frame);
    return frame;
  }

  const doc = frame.ownerDocument;
  ensureThemeObserver(doc);
  const size = frameSize(frame);
  const theme = normalizedTheme(doc);
  const effSwatch = swatch || activePackage.swatch || null;
  const accentDark = sanitizeHexColor(effSwatch?.color);
  const accentLight = sanitizeHexColor(effSwatch?.light_color);
  setStyleProperty(frame, '--profile-frame-color', accentDark);
  setStyleProperty(frame, '--profile-frame-color-light', accentLight);
  applyValues(frame, style.values);

  const existing = Array.from(frame.children).filter(child => child.classList.contains(LAYER_CLASS));
  if (existing.length > 0
      && frame.dataset.profilePackageHash === hash
      && existing.every(node => node.dataset.avatarHash === hash && node.dataset.avatarSize === String(size))) {
    if (frame.dataset.profileStyled !== 'true') frame.dataset.profileStyled = 'true';
    syncDocumentThemes(doc);
    return frame;
  }

  for (const node of existing) node.remove();
  if (style.back) {
    frame.dataset.avatarBack = style.back;
    frame.prepend(createLayer(doc, { layer: 'back', kind: style.back, values: style.values, size, theme, hash }));
  } else {
    delete frame.dataset.avatarBack;
  }
  if (style.frame) frame.append(createLayer(doc, { layer: 'front', kind: style.frame, values: style.values, size, theme, hash }));
  frame.dataset.profileStyled = 'true';
  frame.dataset.profilePackageHash = hash;
  return frame;
}
