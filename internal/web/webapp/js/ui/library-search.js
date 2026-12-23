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

export const ENGINE_PAGE_SIZE = 15;

// Shows one page of the matching rows; a page that no longer exists gives way to the last one.
export function filterEngineRows(container, query, textsOf, page = 1) {
  const needle = normalizeSearchText(query);
  const rows = [...(container?.querySelectorAll('.module-row') || [])];
  const matches = rows.filter(row => !needle || textsOf(row).some(text => normalizeSearchText(text).includes(needle)));
  const pages = Math.max(1, Math.ceil(matches.length / ENGINE_PAGE_SIZE));
  const current = Math.min(page, pages);
  const visible = matches.slice((current - 1) * ENGINE_PAGE_SIZE, current * ENGINE_PAGE_SIZE);
  for (const row of rows) {
    row.classList.toggle('hidden', !visible.includes(row));
    row.classList.toggle('module-row--last', row === visible.at(-1));
  }
  return {total: rows.length, shown: matches.length, page: current, pages};
}

// Rows of the other pages are not displayed; where there is room, the columns keep their places when the page changes.
function keepColumnWidths(table) {
  const heads = [...table.querySelectorAll('thead th')];
  if (heads[0].style.width || table.querySelectorAll('.module-row').length <= ENGINE_PAGE_SIZE) return;
  table.style.width = 'max-content';
  const widths = heads.map(head => head.getBoundingClientRect().width);
  table.style.width = '';
  heads.forEach((head, i) => { if (widths[i]) head.style.width = `${Math.ceil(widths[i])}px`; });
}

const pageArrow = points => `<button type="button" class="btn btn--sm"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="12" height="12" aria-hidden="true"><polyline points="${points}"/></svg></button>`;

function paintEnginePager(pager, page, pages) {
  if (!pager) return;
  pager.classList.toggle('hidden', pages < 2);
  if (pages < 2) return;
  pager.setAttribute('aria-label', t('modules.pages', 'Pages'));
  if (pager.childElementCount !== pages + 2) {
    const numbers = Array.from({length: pages}, (_, i) => `<button type="button" class="btn btn--sm"><span>${i + 1}</span></button>`);
    pager.innerHTML = [pageArrow('15 18 9 12 15 6'), ...numbers, pageArrow('9 18 15 12 9 6')].join('');
  }
  [...pager.children].forEach((button, i) => {
    const target = i === 0 ? page - 1 : i > pages ? page + 1 : i;
    button.dataset.page = target;
    button.disabled = target < 1 || target > pages;
    if (i > 0 && i <= pages) {
      if (i === page) button.setAttribute('aria-current', 'page'); else button.removeAttribute('aria-current');
      return;
    }
    const label = i ? t('modules.page_next', 'Next page') : t('modules.page_prev', 'Previous page');
    button.title = label;
    button.setAttribute('aria-label', label);
  });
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
  const pager = document.getElementById('modules-pager');
  if (!input || !list) return;
  let page = 1;
  const apply = () => {
    const table = list.querySelector('.modules-table');
    if (table) keepColumnWidths(table);
    const {total, shown, pages, ...found} = filterEngineRows(list, input.value, rowTexts, page);
    page = found.page;
    paintEnginePager(pager, page, pages);
    clear?.classList.toggle('hidden', !input.value);
    list.classList.toggle('hidden', total > 0 && shown === 0);
    noMatch?.classList.toggle('hidden', !total || shown > 0);
  };
  const search = () => { page = 1; apply(); };
  const reset = () => { input.value = ''; search(); };
  const label = () => {
    input.setAttribute('aria-label', t('modules.search_placeholder', 'Search modules'));
    clear?.setAttribute('aria-label', t('modules.search_clear', 'Clear search'));
  };
  pager?.addEventListener('click', event => {
    const button = event.target.closest('button[data-page]');
    if (button) { page = Number(button.dataset.page); apply(); }
  });
  input.addEventListener('input', search);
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
