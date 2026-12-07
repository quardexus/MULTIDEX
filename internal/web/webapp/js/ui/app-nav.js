import { defaultAppNavIcon, sanitizeAppNavIcon } from './app-nav-icon.js';
import { currentSection, showSection } from '../router.js';

const MAX_ITEMS = 8;
const MAX_LABEL = 28;

let activeIframe = null;
let activeApp = null;
let activeLabel = '';
const frameMenus = new WeakMap();

export function initAppNav() {
  document.addEventListener('mdx:section-changed', () => {
    const box = document.getElementById('nav-app-items');
    if (box) selectItem(box, frameMenus.get(activeIframe)?.activeId);
  });
  window.addEventListener('message', (e) => {
    if (!activeIframe || e.source !== activeIframe.contentWindow) return;
    const msg = e.data;
    if (!msg || typeof msg !== 'object') return;
    if (msg.type === 'multidex:nav:set') {
      const items = sanitizeItems(msg.items);
      const previous = frameMenus.get(activeIframe);
      const requestedId = Object.prototype.hasOwnProperty.call(msg, 'activeId')
        ? msg.activeId
        : previous?.activeId;
      const activeId = items.some(item => item.id === requestedId) ? requestedId : null;
      frameMenus.set(activeIframe, { app: activeApp, items, activeId });
      renderItems(items, activeId);
    }
    if (msg.type === 'multidex:nav:clear') {
      frameMenus.delete(activeIframe);
      renderItems([]);
    }
  });
}

export function setAppNavTarget(iframe, appName, displayName = appName) {
  const changed = activeIframe !== iframe || activeApp !== appName;
  const label = String(displayName || appName || '');
  const labelChanged = activeLabel !== label;
  activeIframe = iframe;
  activeApp = appName;
  activeLabel = label;
  const saved = frameMenus.get(iframe);
  const menu = saved?.app === appName ? saved : null;
  if (saved && !menu) frameMenus.delete(iframe);
  if (changed || (labelChanged && !menu?.items.length)) {
    renderItems(menu?.items || [], menu?.activeId);
  }
  if (changed) {
    activeIframe?.contentWindow?.postMessage({ type: 'multidex:nav:request' }, '*');
  }
}

export function clearAppNav() {
  activeIframe = null;
  activeApp = null;
  activeLabel = '';
  renderItems([]);
}

function sanitizeItems(raw) {
  if (!Array.isArray(raw)) return [];
  const out = [];
  const seen = new Set();
  for (const item of raw.slice(0, MAX_ITEMS)) {
    if (!item || typeof item !== 'object') continue;
    const id = String(item.id ?? '').slice(0, 64);
    let label = String(item.label ?? '').trim();
    if (!id || !label || seen.has(id)) continue;
    if (label.length > MAX_LABEL) label = label.slice(0, MAX_LABEL - 1) + '…';
    seen.add(id);
    out.push({ id, label, icon: sanitizeAppNavIcon(item.icon) });
  }
  return out;
}

function renderItems(items, activeId = null) {
  const ext = document.getElementById('nav-app-ext');
  const box = document.getElementById('nav-app-items');
  if (!ext || !box) return;
  const frame = activeIframe;
  const app = activeApp;
  const fallback = items.length === 0 && !!frame && !!app;
  if (fallback) items = [{ id: '', label: activeLabel }];
  box.innerHTML = '';
  ext.classList.toggle('hidden', items.length === 0);

  items.forEach(({ id, label, icon }) => {
    const a = document.createElement('a');
    a.className = 'nav-item nav-item--app';
    a.href = '#';
    a.dataset.appNavId = id;
    if (fallback) a.dataset.appNavFallback = 'true';
    a.title = label;
    a.innerHTML = '<span class="nav-label"></span>';
    a.prepend(icon?.cloneNode(true) || defaultAppNavIcon());
    a.querySelector('.nav-label').textContent = label;
    a.addEventListener('click', (e) => {
      e.preventDefault();
      if (activeIframe !== frame || activeApp !== app) return;
      const menu = frameMenus.get(frame);
      if (fallback) {
        if (menu?.items.length) return;
        // An app without the optional navigation SDK still has a way back
        // to its existing document; no synthetic page event is sent to it.
        showSection('app-view');
        return;
      }
      if (!menu?.items.some(item => item.id === id)) return;
      menu.activeId = id;
      showSection('app-view');
      frame?.contentWindow?.postMessage({ type: 'multidex:nav:click', id }, '*');
    });
    box.appendChild(a);
  });
  selectItem(box, activeId);
}

function selectItem(box, activeId) {
  // Retain the app's menu and selection in memory while the shell is open,
  // but only mark a page current when that app's view is actually visible.
  const appVisible = currentSection() === 'app-view';
  box.querySelectorAll('.nav-item--app').forEach(item => {
    const selected = appVisible && (item.dataset.appNavFallback === 'true' || item.dataset.appNavId === activeId);
    item.classList.toggle('active', selected);
    if (selected) item.setAttribute('aria-current', 'page');
    else item.removeAttribute('aria-current');
  });
}
