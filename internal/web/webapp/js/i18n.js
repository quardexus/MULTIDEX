// Supported languages and native names come from the shared build catalog.
// Keep English available if a damaged/offline asset cannot be read.
let LANGS = {en: 'English'};
let _defaultLang = 'en';

const STORAGE_KEY = 'mdx-lang';
let _dict = {};
let _lang = 'en';
let _langRequest = 0;
let _translationRevision = 0;

export function t(key, fallback) {
  return _dict[key] || fallback || key;
}

// The host keeps the chosen theme and language. localStorage is scoped to the
// origin, so another loopback port or a new WebView profile after a restart
// starts without it; here it is only a cache. The shell supplies the writer
// once at start-up; without one (a failed start, a test) a choice stays local.
let _preferenceStore = null;
let _hostLangSettled = false;
let _userChoseLang = false;
let _langLoaded = false;
let _langStorageWired = false;

export function configureUIPreferenceStore(store) {
  _preferenceStore = typeof store === 'function' ? store : null;
}

// A failed write must never break a theme or language switch.
export function persistUIPreference(patch) {
  if (!_preferenceStore) return Promise.resolve();
  return Promise.resolve().then(() => _preferenceStore(patch)).catch(() => {});
}

export function currentLang() { return _lang; }

// Retained translated views depend on dictionary replacements, even for the same locale.
export function translationRevision() { return _translationRevision; }

// ── Live bindings ────────────────────────────────────────────────────────────
// applyTranslations only reaches text that exists in the markup as [data-i18n].
// Text built in JS (chat chips, generated lists, composed labels) is resolved
// once at creation and would stay frozen in the language it was born in. Such
// text binds itself here instead: the element keeps its render function and
// re-runs it on every language change, so translation follows the node rather
// than the engine having to find it. New user-visible strings must go through
// data-i18n or bindText — never a bare t() written into the DOM.
const _bindings = new Set();
const _bindingByElement = new WeakMap();

// bindText renders translated text into el now and again after every language
// change. render receives the current t(). The binding is dropped once the
// element leaves the document, so transient chat nodes cost nothing.
export function bindText(el, render) {
  if (!el) return el;
  const previous = _bindingByElement.get(el);
  if (previous) _bindings.delete(previous);
  const entry = { el, render };
  _bindings.add(entry);
  _bindingByElement.set(el, entry);
  el.textContent = render(t);
  return el;
}

// High-frequency retained presentations replace a bounded subtree instead of
// waiting for a language change to discover its disconnected bindings. This
// keeps the live-binding set bounded during multi-hour benchmark runs.
export function unbindText(root) {
  if (!root) return;
  for (const entry of _bindings) {
    if (entry.el === root || root.contains?.(entry.el)) {
      _bindings.delete(entry);
      _bindingByElement.delete(entry.el);
    }
  }
}

function refreshBindings() {
  for (const entry of _bindings) {
    if (!entry.el.isConnected) {
      _bindings.delete(entry);
      _bindingByElement.delete(entry.el);
      continue;
    }
    entry.el.textContent = entry.render(t);
  }
}

// hostLang is the host's stored choice: a language code, null when the host
// answered that none is stored, undefined when the host's answer is not known.
export async function initI18n(hostLang = undefined) {
  try {
    const response = await fetch('languages.json');
    if (!response.ok) throw new Error('language catalog is unavailable');
    const catalog = await response.json();
    if (catalog.version !== '1.0' || !Array.isArray(catalog.languages) || !catalog.languages.length ||
        catalog.languages.some(language => !/^[a-z]{2}$/.test(language.code) ||
          typeof language.native_name !== 'string' || !language.native_name.trim())) {
      throw new Error('invalid language catalog');
    }
    const languages = Object.fromEntries(catalog.languages.map(language => [language.code, language.native_name]));
    if (!languages[catalog.default_locale] || Object.keys(languages).length !== catalog.languages.length) {
      throw new Error('invalid default language or duplicate locale');
    }
    LANGS = languages;
    _defaultLang = catalog.default_locale;
  } catch (_) {
    // The shell still starts with the English markup defaults.
  }
  let saved = null;
  try { saved = localStorage.getItem(STORAGE_KEY); } catch (_) { /* sandboxed */ }
  const nav = (navigator.language || _defaultLang).slice(0, 2).toLowerCase();
  // The host's copy wins over the local cache. A choice that exists only
  // locally (made before the host kept it) moves to the host once, and only
  // when the host is known to hold none: an answer that has not arrived must
  // not be overwritten with the cache.
  const hostChoice = typeof hostLang === 'string' && LANGS[hostLang] ? hostLang : null;
  const start = hostChoice || (saved && LANGS[saved] ? saved : (LANGS[nav] ? nav : _defaultLang));
  _hostLangSettled = hostLang !== undefined;
  if (hostChoice) {
    try { localStorage.setItem(STORAGE_KEY, hostChoice); } catch (_) { /* sandboxed */ }
  } else if (hostLang !== undefined && saved && LANGS[saved]) {
    void persistUIPreference({ ui_lang: saved });
  }
  await setLang(start, false);
  if (!_langStorageWired && typeof window !== 'undefined' && window.addEventListener) {
    _langStorageWired = true;
    window.addEventListener('storage', event => {
      if (event.key === STORAGE_KEY && LANGS[event.newValue] && event.newValue !== _lang) {
        void setLang(event.newValue, false);
      }
    });
  }
  wireSelector();
}

// adoptHostLang applies a host answer that arrived after the first paint. An
// answer initI18n already had is settled and is not applied or moved twice.
export async function adoptHostLang(hostLang) {
  if (hostLang === undefined || _hostLangSettled || _userChoseLang) return;
  _hostLangSettled = true;
  if (typeof hostLang === 'string' && LANGS[hostLang]) {
    if (hostLang === _lang) return;
    try { localStorage.setItem(STORAGE_KEY, hostLang); } catch (_) { /* sandboxed */ }
    await setLang(hostLang, false);
    return;
  }
  let saved = null;
  try { saved = localStorage.getItem(STORAGE_KEY); } catch (_) { /* sandboxed */ }
  if (saved && LANGS[saved]) void persistUIPreference({ ui_lang: saved });
}

async function setLang(next, persist = true) {
  const requestedLang = LANGS[next] ? next : _defaultLang;
  const request = ++_langRequest;
  if (persist) _userChoseLang = true;
  let dictionary = null;
  let loaded = false;
  try {
    const resp = await fetch(`i18n/${requestedLang}.json`);
    if (resp.ok) {
      dictionary = await resp.json();
      loaded = true;
    }
  } catch (_) {
    loaded = false;
  }
  if (request !== _langRequest) return;
  if (!loaded) {
    if (_langLoaded) {
      const selector = document.getElementById('languageSetting');
      if (selector) selector.value = _lang;
      console.warn(`Failed to load translations for "${requestedLang}"; keeping "${_lang}".`);
      return;
    }
    dictionary = {};
  }
  if (persist) {
    try { localStorage.setItem(STORAGE_KEY, requestedLang); } catch (_) { /* sandboxed */ }
    void persistUIPreference({ ui_lang: requestedLang });
  }
  // Publish the locale and its dictionary together. Permission updates may render
  // during either await above and must keep using the previous complete pair.
  _lang = requestedLang;
  _dict = dictionary;
  _langLoaded = loaded;
  ++_translationRevision;
  document.documentElement.lang = _lang;
  document.documentElement.dir = _lang === 'ar' ? 'rtl' : 'ltr';
  applyTranslations();
  refreshBindings();
  // JS-rendered strings (busy labels, dynamic lists) re-translate on this.
  document.dispatchEvent(new CustomEvent('mdx:lang-changed', { detail: { lang: _lang } }));
}

function applyTranslations(root = document) {
  // A key missing from the active locale must fall back to the ENGLISH
  // markup default, not to whatever language happened to be applied last.
  // The original markup text is captured on first touch, before the first
  // overwrite loses it.
  root.querySelectorAll('[data-i18n]').forEach(el => {
    if (!('i18nDefault' in el.dataset)) el.dataset.i18nDefault = el.textContent;
    el.textContent = _dict[el.dataset.i18n] || el.dataset.i18nDefault;
  });
  root.querySelectorAll('[data-i18n-placeholder]').forEach(el => {
    if (!('i18nPlaceholderDefault' in el.dataset)) el.dataset.i18nPlaceholderDefault = el.placeholder || '';
    el.placeholder = _dict[el.dataset.i18nPlaceholder] || el.dataset.i18nPlaceholderDefault;
  });
  root.querySelectorAll('[data-i18n-title]').forEach(el => {
    if (!('i18nTitleDefault' in el.dataset)) el.dataset.i18nTitleDefault = el.title || '';
    el.title = _dict[el.dataset.i18nTitle] || el.dataset.i18nTitleDefault;
  });
}

function wireSelector() {
  const sel = document.getElementById('languageSetting');
  if (!sel) return;
  sel.innerHTML = Object.entries(LANGS)
    .map(([code, name]) => `<option value="${code}"${code === _lang ? ' selected' : ''}>${name}</option>`)
    .join('');
  sel.addEventListener('change', () => setLang(sel.value));
}
