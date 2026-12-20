import { t } from '../i18n.js';
import { getModuleMetadata } from './module-metadata.js';

// Library search: filters the installed module cards as the user types.

// Full-width IME input, letter case and runs of white space do not change a match.
export function normalizeSearchText(value) {
  return String(value ?? '').normalize('NFKC').toLowerCase().replace(/\s+/g, ' ').trim();
}

// A group left without a visible card hides; its count shows the visible cards.
export function filterLibraryCards(grid, query, textsOf) {
  const needle = normalizeSearchText(query);
  const cards = [...(grid?.querySelectorAll('.app-card-large') || [])];
  let shown = 0;
  for (const card of cards) {
    const match = !needle || textsOf(card).some(text => normalizeSearchText(text).includes(needle));
    card.classList.toggle('hidden', !match);
    if (match) shown += 1;
  }
  for (const group of grid?.querySelectorAll('.module-group') || []) {
    const visible = group.querySelectorAll('.app-card-large:not(.hidden)').length;
    group.classList.toggle('hidden', !visible);
    const count = group.querySelector('.module-group-count');
    // An unchanged count is not rewritten, so the grid observer settles.
    if (count && count.textContent !== String(visible)) count.textContent = String(visible);
  }
  return {total: cards.length, shown};
}

function cardTexts(card) {
  const name = card.dataset.name || '';
  return [card.querySelector('.app-card-name')?.textContent, name, getModuleMetadata(name)?.description];
}

export function filterEngineRows(container, query, textsOf) {
  const needle = normalizeSearchText(query);
  const rows = [...(container?.querySelectorAll('.module-row') || [])];
  let shown = 0;
  for (const row of rows) {
    const match = !needle || textsOf(row).some(text => normalizeSearchText(text).includes(needle));
    row.classList.toggle('hidden', !match);
    if (match) shown += 1;
  }
  return {total: rows.length, shown};
}

function rowTexts(row) {
  const name = row.dataset.name || '';
  const port = row.querySelector('.module-cell-num')?.textContent;
  return [
    row.querySelector('.module-display-name')?.textContent,
    name,
    getModuleMetadata(name)?.description,
    port && port !== '—' ? port : '',
  ];
}

export function initEngineSearch() {
  const input = document.getElementById('modules-search');
  const clear = document.getElementById('modules-search-clear');
  const list = document.getElementById('modules-list');
  const noMatch = document.getElementById('modules-no-match');
  if (!input || !list) return;
  const apply = () => {
    const {total, shown} = filterEngineRows(list, input.value, rowTexts);
    clear?.classList.toggle('hidden', !input.value);
    list.classList.toggle('hidden', total > 0 && shown === 0);
    noMatch?.classList.toggle('hidden', !total || shown > 0);
  };
  const reset = () => { input.value = ''; apply(); };
  const label = () => {
    input.setAttribute('aria-label', t('modules.search_placeholder', 'Search modules'));
    clear?.setAttribute('aria-label', t('modules.search_clear', 'Clear search'));
  };
  input.addEventListener('input', apply);
  input.addEventListener('keydown', event => {
    if (event.key !== 'Escape' || !input.value) return;
    event.preventDefault();
    event.stopPropagation();
    reset();
  });
  clear?.addEventListener('click', () => { reset(); input.focus(); });
  document.addEventListener('mdx:lang-changed', label);
  // Every Engine status refresh replaces the table: keep the active filter applied.
  new MutationObserver(apply).observe(list, {childList: true, subtree: true});
  label();
  apply();
}

export function initLibrarySearch() {
  const input = document.getElementById('apps-search');
  const clear = document.getElementById('apps-search-clear');
  const grid = document.getElementById('apps-list');
  const noMatch = document.getElementById('apps-no-match');
  if (!input || !grid) return;
  const apply = () => {
    const {total, shown} = filterLibraryCards(grid, input.value, cardTexts);
    clear?.classList.toggle('hidden', !input.value);
    noMatch?.classList.toggle('hidden', !total || shown > 0);
  };
  const reset = () => { input.value = ''; apply(); };
  const label = () => {
    input.setAttribute('aria-label', t('modules.search_label', 'Search the library'));
    clear?.setAttribute('aria-label', t('modules.search_clear', 'Clear search'));
  };
  input.addEventListener('input', apply);
  input.addEventListener('keydown', event => {
    if (event.key !== 'Escape' || !input.value) return;
    event.preventDefault();
    event.stopPropagation();
    reset();
  });
  clear?.addEventListener('click', () => { reset(); input.focus(); });
  document.addEventListener('mdx:lang-changed', label);
  // Every Library render replaces the cards: filter the new ones before they paint.
  new MutationObserver(apply).observe(grid, {childList: true, subtree: true});
  const main = typeof document.querySelector === 'function' ? document.querySelector('.main-content') : null;
  const header = typeof document.querySelector === 'function' ? document.querySelector('#section-apps .section-header') : null;
  if (main && header) {
    const syncSticky = () => header.classList.toggle('is-stuck', main.scrollTop > 4);
    main.addEventListener('scroll', syncSticky, {passive: true});
    syncSticky();
  }
  label();
  apply();
}
