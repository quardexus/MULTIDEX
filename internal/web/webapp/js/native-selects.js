// Improve only ordinary single-line native selects. Keep the original control,
// its layout, options, focus and events; authored/custom pickers own their UI.
const marker = 'data-mdx-native-select';
const caretProperty = '--_mdx-native-select-caret';
const paddingProperty = '--_mdx-native-select-padding';
const installations = new WeakMap();
const defaults = `
select[${marker}] {
  -webkit-appearance: none !important;
  appearance: none !important;
  padding-inline-end: max(34px, var(${paddingProperty})) !important;
  background-image: var(${caretProperty}) !important;
  background-position: right 10px center !important;
  background-size: 12px 12px !important;
  background-repeat: no-repeat !important;
}
select[${marker}="rtl"] { background-position: left 10px center !important; }
@media (forced-colors: active) {
  select[${marker}] {
    -webkit-appearance: auto !important;
    appearance: auto !important;
    background-image: none !important;
    padding-inline-end: var(${paddingProperty}) !important;
  }
}`;

export function initNativeSelects(doc = document) {
  if (installations.has(doc)) return installations.get(doc);
  const view = doc.defaultView;
  if (!view?.getComputedStyle || !view.MutationObserver || !doc.documentElement) return null;
  const style = doc.createElement('style');
  style.id = '__mdx-native-selects__'; style.textContent = defaults;
  (doc.head || doc.documentElement).appendChild(style);
  const tracked = new Set(), pending = new Set(), owned = new WeakMap();
  let frame = 0, disposed = false;
  const setProperty = (select, name, value) => {
    if (select.style.getPropertyValue(name) !== value) select.style.setProperty(name, value);
  };
  function release(select) {
    const previous = owned.get(select);
    if (!previous) return;
    select.removeAttribute(marker);
    for (const [name, value, priority] of previous.original) {
      if (value) select.style.setProperty(name, value, priority); else select.style.removeProperty(name);
    }
    owned.delete(select);
  }
  function customCaret(select) {
    const parent = select.parentElement;
    if (!parent) return false;
    if (parent.closest('.mdx-select-picker,[role="combobox"]')) return true;
    // Check the immediate wrapper, not decorative ancestors of the whole form.
    for (const pseudo of ['::before', '::after']) {
      const css = view.getComputedStyle(parent, pseudo);
      if (!['none', 'normal', ''].includes(css.content) && css.display !== 'none' &&
          ['absolute', 'fixed'].includes(css.position)) return true;
    }
    return [...parent.children].some(node => node !== select &&
      node.matches('[data-select-arrow],.select-arrow,.select-caret,.dropdown-arrow,.dropdown-caret'));
  }
  function update(select) {
    if (!select.isConnected || select.ownerDocument !== doc) { tracked.delete(select); release(select); return; }
    // Temporarily remove just our selector, so late authored CSS is evaluated
    // without our own appearance/background overrides. No paint occurs here.
    if (owned.has(select)) select.removeAttribute(marker);
    const css = view.getComputedStyle(select);
    const rect = select.getBoundingClientRect();
    const native = !select.multiple && select.size <= 1 &&
      !select.closest('[hidden],[aria-hidden="true"],[data-mdx-native-select-custom]') &&
      select.getClientRects().length && css.visibility !== 'hidden' && css.opacity !== '0' &&
      rect.width > 2 && rect.height > 2 && css.clip === 'auto' && css.clipPath === 'none' &&
      ['auto', 'menulist', 'menulist-button'].includes(css.appearance || css.webkitAppearance) &&
      css.backgroundImage === 'none' && !customCaret(select);
    if (!native) { release(select); return; }
    let previous = owned.get(select);
    if (!previous) {
      previous = {original: [caretProperty, paddingProperty].map(name =>
        [name, select.style.getPropertyValue(name), select.style.getPropertyPriority(name)])};
      owned.set(select, previous);
    }
    const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 12 12"><path d="M3 4.5 6 7.5 9 4.5" fill="none" stroke="${css.color}" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg>`;
    setProperty(select, caretProperty, `url("data:image/svg+xml,${encodeURIComponent(svg)}")`);
    setProperty(select, paddingProperty, css.paddingInlineEnd);
    select.setAttribute(marker, css.direction === 'rtl' ? 'rtl' : 'ltr');
    previous.style = select.getAttribute('style');
  }
  function flush() {
    frame = 0;
    const work = [...pending]; pending.clear();
    for (const select of work) update(select);
  }
  function enqueue(select) {
    if (disposed) return;
    tracked.add(select); pending.add(select);
    if (!frame) frame = view.requestAnimationFrame(flush);
  }
  function collect(node, remove = false) {
    if (node.nodeType !== 1) return;
    const selects = node.matches('select') ? [node] : node.querySelectorAll('select');
    for (const select of selects) {
      if (remove) { tracked.delete(select); pending.delete(select); release(select); }
      else enqueue(select);
    }
  }
  const refresh = () => { for (const select of tracked) enqueue(select); };
  const stylesheet = node => node?.nodeType === 1 && node !== style &&
    (node.tagName === 'STYLE' || node.tagName === 'LINK' && node.rel === 'stylesheet');
  const observer = new view.MutationObserver(records => {
    for (const record of records) {
      const target = record.target;
      if (target === style || target.parentNode === style || record.attributeName === marker) continue;
      if (record.type === 'attributes') {
        if (record.attributeName === 'style' && owned.get(target)?.style === target.getAttribute('style')) continue;
        if (stylesheet(target)) { refresh(); continue; }
        // Iterate the small control set, never the streaming chat DOM.
        for (const select of tracked) if (target === select || target.contains(select) || target.parentElement === select.parentElement) enqueue(select);
        continue;
      }
      if (stylesheet(target) || stylesheet(target.parentNode)) { refresh(); continue; }
      if (record.type !== 'childList') continue;
      for (const node of record.removedNodes) { if (stylesheet(node)) refresh(); collect(node, true); }
      for (const node of record.addedNodes) { if (stylesheet(node)) refresh(); collect(node); }
      for (const select of tracked) if (select.parentElement === target) enqueue(select);
      const select = target.nodeType === 1 ? target.closest('select') : null;
      if (select) enqueue(select);
    }
  });
  observer.observe(doc.documentElement, {subtree: true, childList: true, characterData: true, attributes: true});
  const ready = () => collect(doc.documentElement);
  const loaded = event => { if (stylesheet(event.target)) refresh(); };
  const focused = event => { if (event.target?.tagName === 'SELECT') enqueue(event.target); };
  const transitioned = event => {
    if (event.propertyName !== 'color') return;
    for (const select of tracked) if (event.target === select || event.target.contains(select)) enqueue(select);
  };
  const media = ['(forced-colors: active)', '(prefers-color-scheme: dark)'].map(query => view.matchMedia(query));
  for (const query of media) query.addEventListener('change', refresh);
  if (doc.readyState === 'loading') doc.addEventListener('DOMContentLoaded', ready, {once: true}); else ready();
  doc.addEventListener('load', loaded, true);
  doc.addEventListener('focusin', focused);
  doc.addEventListener('transitionend', transitioned);
  view.addEventListener('resize', refresh);
  const instance = {refresh, dispose() {
    disposed = true; observer.disconnect(); view.cancelAnimationFrame(frame);
    doc.removeEventListener('DOMContentLoaded', ready); doc.removeEventListener('load', loaded, true);
    doc.removeEventListener('focusin', focused); view.removeEventListener('resize', refresh);
    doc.removeEventListener('transitionend', transitioned);
    for (const query of media) query.removeEventListener('change', refresh);
    for (const select of tracked) release(select);
    tracked.clear(); pending.clear(); style.remove(); installations.delete(doc);
  }};
  installations.set(doc, instance);
  return instance;
}
