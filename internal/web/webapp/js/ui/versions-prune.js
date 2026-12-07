// SPDX-License-Identifier: BSD-3-Clause
// "Delete old versions" in the Versions dialog: what the preview and the
// result look like. Every string is bound, so a language switch while the
// preview is open translates it in place. The flow itself lives in apps.js.

import { bindText, currentLang } from '../i18n.js';
import { fillTemplate, pruneReasonText, pruneTotalSize } from './versions-prune-model.js';

function element(tag, className = '', text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function bound(tag, className, render) {
  const node = element(tag, className);
  bindText(node, render);
  return node;
}

function formatDate(value) {
  const date = new Date(value);
  if (!value || Number.isNaN(date.getTime()) || date.getFullYear() < 2000) return '—';
  try { return date.toLocaleString(currentLang(), { dateStyle: 'medium', timeStyle: 'short' }); }
  catch { return date.toISOString().slice(0, 16).replace('T', ' '); }
}

const deleteColumns = [['versions.col_version', 'Version'], ['versions.col_channel', 'Channel'], ['versions.col_date', 'Date'], ['versions.col_size', 'Size']];
const keepColumns = [['versions.col_version', 'Version'], ['versions.col_channel', 'Channel'], ['versions.col_reason', 'Reason']];

function versionTable(items, kind, formatBytes) {
  const table = element('table', `versions-table versions-prune-table versions-prune-table--${kind}`);
  const head = element('tr');
  for (const [key, fallback] of kind === 'delete' ? deleteColumns : keepColumns) head.append(bound('th', '', tr => tr(key, fallback)));
  table.append(element('thead'));
  table.tHead.append(head);
  const body = element('tbody');
  for (const item of items) {
    const row = element('tr');
    row.dataset.version = item.version;
    row.dataset.channel = item.channel || 'stable';
    const version = element('td', 'versions-prune-version');
    version.append(element('strong', '', `v${item.version}`));
    row.append(version, element('td', 'versions-prune-channel', item.channel || 'stable'));
    if (kind === 'delete') {
      row.append(bound('td', 'versions-prune-date', () => formatDate(item.published_at)), element('td', 'versions-prune-size', formatBytes(item.size)));
    } else {
      const reason = bound('td', 'versions-prune-reason', tr => pruneReasonText(tr, item.reasons));
      reason.dataset.reasons = (item.reasons || []).join(' ');
      row.append(reason);
    }
    body.append(row);
  }
  table.append(body);
  return table;
}

// A single line while the preview loads or a lost answer is checked.
export function renderPruneMessage(body, key, fallback, values) {
  body.replaceChildren(bound('div', 'versions-loading versions-prune-status', tr => fillTemplate(tr(key, fallback), values)));
}

export function renderPrunePreview(body, preview, formatBytes) {
  const deletions = Array.isArray(preview?.delete) ? preview.delete : [];
  const kept = Array.isArray(preview?.keep) ? preview.keep : [];
  const section = element('section', 'versions-prune');
  section.dataset.state = deletions.length ? 'preview' : 'nothing';
  const heading = bound('h4', 'versions-prune-heading', tr => tr('versions.prune_open', 'Delete old versions'));
  heading.id = 'versionsPruneHeading';
  section.setAttribute('aria-labelledby', heading.id);
  section.append(heading);
  if (deletions.length) {
    const size = Number.isFinite(preview.delete_size) ? preview.delete_size : pruneTotalSize(deletions);
    section.append(bound('p', 'versions-prune-summary', tr => fillTemplate(tr('versions.prune_summary',
      'Versions to delete: {count} · Space freed: {size}'), { count: deletions.length, size: formatBytes(size) })));
    section.append(bound('h5', 'versions-prune-subheading', tr => tr('versions.prune_delete_heading', 'Will be deleted')));
    section.append(versionTable(deletions, 'delete', formatBytes));
  } else {
    section.append(bound('p', 'versions-prune-summary versions-prune-nothing', tr => tr('versions.prune_nothing', 'There are no old versions to delete.')));
  }
  if (kept.length) {
    section.append(bound('h5', 'versions-prune-subheading', tr => tr('versions.prune_keep_heading', 'Will be kept')));
    section.append(versionTable(kept, 'keep', formatBytes));
  }
  body.replaceChildren(section);
  return deletions.length;
}

export function renderPruneFailure(body, message) {
  const section = element('section', 'versions-prune');
  section.dataset.state = 'failed';
  section.append(bound('h4', 'versions-prune-heading', tr => tr('versions.prune_open', 'Delete old versions')));
  section.append(bound('p', 'versions-prune-warning', tr => fillTemplate(tr('versions.prune_load_failed', 'Could not prepare the list: {error}'), { error: message })));
  body.replaceChildren(section);
}

function versionLine(item, render) {
  const line = element('li');
  line.dataset.version = item.version;
  line.dataset.channel = item.channel || 'stable';
  line.append(element('strong', '', `v${item.version}`), element('span', 'versions-prune-result-channel', ` · ${item.channel || 'stable'}`));
  if (render) line.append(bound('span', 'versions-prune-result-detail', render));
  return line;
}

function resultGroup(section, outcome, items, render, lineRender) {
  if (!items.length) return;
  const group = element('div', 'versions-prune-result-group');
  group.dataset.outcome = outcome;
  group.append(bound('p', 'versions-prune-result-line', render));
  if (lineRender) {
    const list = element('ul', 'versions-prune-result-list');
    for (const item of items) list.append(versionLine(item, lineRender(item)));
    group.append(list);
  }
  section.append(group);
}

// The outcome stays above the refreshed list until the dialog closes.
export function pruneResultElement(outcome, formatBytes) {
  const section = element('section', 'versions-prune-result');
  section.setAttribute('role', 'status');
  if (outcome.error) {
    section.dataset.outcome = 'failed';
    section.append(bound('p', 'versions-prune-result-line', tr => fillTemplate(tr('versions.prune_failed', 'Could not delete old versions: {error}'), { error: outcome.error })));
    return section;
  }
  if (outcome.unknown) {
    section.dataset.outcome = 'unknown';
    section.append(bound('p', 'versions-prune-result-line', tr => fillTemplate(tr('versions.prune_unknown',
      'No response arrived and the version list could not be read, so the outcome is unknown: {error}'), { error: outcome.unknown })));
    return section;
  }
  if (outcome.reconciled) {
    const { deleted, remaining } = outcome.reconciled;
    section.dataset.outcome = 'reconciled';
    section.append(bound('p', 'versions-prune-result-line', tr => fillTemplate(tr('versions.prune_reconciled',
      'No response arrived. According to the version list — deleted: {deleted}, still present: {remaining}.'), { deleted: deleted.length, remaining: remaining.length })));
    if (remaining.length) {
      const list = element('ul', 'versions-prune-result-list');
      for (const item of remaining) list.append(versionLine(item));
      section.append(list);
    }
    return section;
  }
  const results = Array.isArray(outcome.results) ? outcome.results : [];
  const by = status => results.filter(item => item.status === status);
  const deleted = by('deleted');
  section.dataset.outcome = by('failed').length ? 'partial' : 'done';
  section.append(bound('p', 'versions-prune-result-line versions-prune-result-deleted', tr => fillTemplate(tr('versions.prune_result_deleted',
    'Deleted: {count} · Space freed: {size}'), { count: deleted.length, size: formatBytes(outcome.freed ?? pruneTotalSize(deleted)) })));
  resultGroup(section, 'cleanup', deleted.filter(item => item.cleanup_error), tr => tr('versions.prune_cleanup_pending', 'Deleted, but some files could not be removed yet:'),
    item => () => ` — ${item.cleanup_error}`);
  resultGroup(section, 'kept', by('kept'), tr => fillTemplate(tr('versions.prune_result_kept', 'Kept: {count}'), { count: by('kept').length }),
    item => tr => ` — ${pruneReasonText(tr, item.reasons)}`);
  resultGroup(section, 'failed', by('failed'), tr => fillTemplate(tr('versions.prune_result_failed', 'Not deleted because of an error: {count}'), { count: by('failed').length }),
    item => () => ` — ${item.error || ''}`);
  resultGroup(section, 'missing', by('missing'), tr => fillTemplate(tr('versions.prune_result_missing', 'Already deleted earlier: {count}'), { count: by('missing').length }));
  return section;
}

export function pruneResultToast(tr, outcome, formatBytes) {
  if (outcome.error) return fillTemplate(tr('versions.prune_failed', 'Could not delete old versions: {error}'), { error: outcome.error });
  if (outcome.unknown) return fillTemplate(tr('versions.prune_unknown', 'No response arrived and the version list could not be read, so the outcome is unknown: {error}'), { error: outcome.unknown });
  if (outcome.reconciled) return fillTemplate(tr('versions.prune_reconciled', 'No response arrived. According to the version list — deleted: {deleted}, still present: {remaining}.'),
    { deleted: outcome.reconciled.deleted.length, remaining: outcome.reconciled.remaining.length });
  const deleted = (outcome.results || []).filter(item => item.status === 'deleted');
  return fillTemplate(tr('versions.prune_result_deleted', 'Deleted: {count} · Space freed: {size}'), { count: deleted.length, size: formatBytes(outcome.freed ?? pruneTotalSize(deleted)) });
}
