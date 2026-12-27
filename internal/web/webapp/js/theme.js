// Shell-side UI context (theme + language) for module iframes (v1 contract):
// initial values ride the iframe src query parameters (__multidex_theme /
// __multidex_lang), live switches are a multidex:ui:context postMessage to
// every open module frame. Only the theme NAME crosses the boundary — palettes
// stay private to each app.
import { repaintHiddenFrames } from './frame-repaint.js';
import { currentLang, persistUIPreference } from './i18n.js';

const STORAGE_KEY = 'mdx-theme';
const THEMES = new Set(['quardex', 'dark', 'light']);
const DEFAULT_THEME = 'quardex';
const TAB_FRAMES = '#app-frames iframe';
const APP_FRAMES = `${TAB_FRAMES}, #mdx-background-frames iframe`;

let _theme = DEFAULT_THEME;
let _userChoseTheme = false;
const loadedFrames = new WeakSet();

export function currentTheme() { return _theme; }

export function initTheme() {
  let saved = null;
  try { saved = localStorage.getItem(STORAGE_KEY); } catch (_) { /* sandboxed */ }
  if (THEMES.has(saved)) _theme = saved;
  document.documentElement.dataset.mdxTheme = _theme;
  // A switch may precede the child's SDK listener or an internal navigation
  // may omit the initial query parameters. Resend the latest snapshot on load.
  document.addEventListener('mdx:lang-changed', broadcastUIContext);
  document.addEventListener('mdx:theme-changed', broadcastUIContext);
  document.addEventListener('load', sendLoadedFrameUIContext, true);
  // Another window of this shell, such as a separate module window.
  window.addEventListener('storage', event => {
    if (event.key === STORAGE_KEY && THEMES.has(event.newValue) && event.newValue !== _theme) applyTheme(event.newValue);
  });
}

// Called by the settings theme picker; persists the choice and repaints the
// shell. Names outside the contract allowlist are ignored.
export function setTheme(next) {
  if (!THEMES.has(next)) return;
  _userChoseTheme = true;
  if (next === _theme) return;
  applyTheme(next);
  void persistUIPreference({ ui_theme: _theme });
}

function applyTheme(next) {
  _theme = next;
  try { localStorage.setItem(STORAGE_KEY, _theme); } catch (_) { /* sandboxed */ }
  document.documentElement.dataset.mdxTheme = _theme;
  document.dispatchEvent(new CustomEvent('mdx:theme-changed', { detail: { theme: _theme } }));
}

// Reconciles with the host's copy once it is known. The host wins over the
// origin-scoped local cache; when the host has none yet, a theme chosen only
// locally moves to it once.
export function adoptHostTheme(hostTheme) {
  if (_userChoseTheme) return;
  if (THEMES.has(hostTheme)) {
    if (hostTheme !== _theme) applyTheme(hostTheme);
    return;
  }
  let saved = null;
  try { saved = localStorage.getItem(STORAGE_KEY); } catch (_) { /* sandboxed */ }
  if (THEMES.has(saved)) void persistUIPreference({ ui_theme: saved });
}

// Stamps the CURRENT theme and language onto a URL in place. Called at every
// iframe.src assignment, so a reload after a switch never resurrects stale
// values.
export function applyUIContext(url) {
  url.searchParams.set('__multidex_theme', _theme);
  url.searchParams.set('__multidex_lang', currentLang());
}

function sendUIContext(frame, repaint = 0) {
  const message = { type: 'multidex:ui:context', v: 1, theme: _theme, lang: currentLang(), ...(repaint ? { repaint } : {}) };
  // Opaque sandbox origins cannot be named as targetOrigin. The payload is
  // non-secret and the SDK separately requires this exact parent window with
  // a non-null (shell) origin.
  try { frame.contentWindow?.postMessage(message, '*'); } catch (_) { /* detached frame */ }
}

function sendLoadedFrameUIContext(event) {
  if (!event.target?.matches?.(APP_FRAMES)) return;
  loadedFrames.add(event.target);
  sendUIContext(event.target);
}

function broadcastUIContext() {
  document.querySelectorAll(APP_FRAMES).forEach(frame => sendUIContext(frame));
  void repaintHiddenFrames(() => [...document.querySelectorAll(TAB_FRAMES)].filter(frame => loadedFrames.has(frame)), sendUIContext);
}
