// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
import { api, listen } from '../api.js';
import { t } from '../i18n.js';
import { showSection } from '../router.js';
import { createContextLogReader } from './context-log-data.js';

const reader = createContextLogReader(api);
let selectedSession = '', generation = 0, refreshTimer = null, initialized = false, activeLoad = null, dirty = false;
const isVisible = () => document.getElementById('section-contextlog')?.classList.contains('active');
const bytes = value => new TextEncoder().encode(value).length;

export function initContextLog() {
  if (initialized) return;
  initialized = true;
  listen('agent_session_changed', event => { if (event.payload?.session_id === selectedSession) scheduleRefresh(); });
  document.addEventListener('mdx:lang-changed', scheduleRefresh);
  window.addEventListener('pagehide', () => { generation++; clearTimeout(refreshTimer); });
}

// The panel supplies its actual selection. Background presentations and lists
// cannot choose a different conversation while the user inspects this view.
export function selectContextLogSession(id) {
  if (selectedSession === (id || '')) return;
  selectedSession = id || '';
  generation++;
  if (isVisible()) { status(t('home.loading')); void load(); }
}

export function openContextLog() {
  // Opening is a new visibility epoch even when an earlier hidden read has
  // not settled yet. That read must never become current again on reopen.
  generation++;
  showSection('contextlog');
  if (document.getElementById('contextLogBody')?.firstElementChild?.dataset.sessionId !== selectedSession) status(t('home.loading'));
  return load();
}

function scheduleRefresh() {
  if (!isVisible()) return;
  if (refreshTimer !== null) return;
  refreshTimer = setTimeout(() => { refreshTimer = null; void load(); }, 400);
}

function status(message, error = false) {
  const body = document.getElementById('contextLogBody');
  if (!body) return;
  const panel = document.createElement('div');
  panel.className = 'panel';
  panel.style.color = error ? 'var(--danger)' : 'var(--muted)';
  panel.style.padding = error ? '14px' : '28px';
  if (!error) panel.style.textAlign = 'center';
  panel.textContent = message;
  body.replaceChildren(panel);
}

async function load() {
  clearTimeout(refreshTimer);
  refreshTimer = null;
  if (activeLoad?.id === selectedSession && activeLoad.generation === generation) { dirty = true; return; }
  const own = ++generation, id = selectedSession;
  const current = () => own === generation && id === selectedSession && isVisible();
  if (!id) { if (current()) status(t('ctxlog.no_session')); return; }
  const job = { id, generation: own };
  activeLoad = job; dirty = false;
  try {
    const context = await reader.load(id, current);
    if (!context || !current()) return;
    if (context.unavailable) { status(t('ctxlog.no_archive')); return; }
    const body = document.getElementById('contextLogBody');
    if (!body) return;
    const openKeys = new Set([...body.querySelectorAll('details[open]')].map(node => node.dataset.key));
    const scroller = document.querySelector('.main-content') || document.scrollingElement;
    const nearBottom = scroller && scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 60;
    const rendered = renderContext(context, openKeys, current);
    body.replaceChildren(rendered.root);
    rendered.hydrate.forEach(fn => { void fn(); });
    if (nearBottom) scroller.scrollTop = scroller.scrollHeight;
  } catch (error) {
    if (current()) status(error.message, true);
  } finally {
    if (activeLoad === job) {
      activeLoad = null;
      if (dirty) { dirty = false; scheduleRefresh(); }
    }
  }
}

function factText(fact) {
  if (!fact || !Number.isFinite(fact.tokens) || fact.tokens <= 0) return '?';
  const precision = fact.precision === 'reported' ? t('agent.capacity_reported') :
    fact.precision === 'configured' ? t('ctxlog.configured') : fact.precision === 'estimated' ? t('agent.capacity_estimated') : '?';
  return `${fact.relation === 'lower_bound' ? '≥' : ''}${fact.tokens} (${precision}; ${fact.source || '?'})`;
}

function renderContext(context, openKeys, current) {
  const { id, callID, prefix, input, terminal, turn } = context;
  const root = document.createElement('div'), hydrate = [];
  root.className = 'ctxlog';
  root.dataset.sessionId = id; root.dataset.callId = callID;
  root.dataset.seq = String(prefix.seq); root.dataset.bytes = String(prefix.bytes);
  const head = document.createElement('div');
  head.className = 'ctxlog-meta';
  const parts = [id, input.provider || '?', `${t('ctxlog.requested')}: ${input.model || '?'}`,
    `${t('agent.capacity_reported')}: ${terminal?.reported_model || '?'}`, context.mode || 'answer', callID];
  if (context.active) parts.push('●');
  if (!prefix.sealed || prefix.unknown_tail) parts.push(t('chat.incomplete'));
  parts.push(`${t('agent.capacity_window')}: ${factText(terminal?.capacity?.context_window)}`);
  parts.push(`${t('ctxlog.output_cap')}: ${factText(terminal?.capacity?.output_cap)}`);
  const usage = terminal?.usage;
  for (const [field, label] of [['input_tokens', 'agent.memory_input'], ['output_tokens', 'agent.memory_output'],
    ['cache_read_tokens', 'agent.memory_cache_read'], ['cache_write_tokens', 'agent.memory_cache_write']]) {
    if (typeof usage?.[field] === 'number') parts.push(`${t(label)}: ${usage[field]}`);
  }
  if (usage?.source) parts.push(`${t('agent.memory_usage_source')}: ${usage.source}`);
  if (typeof turn?.elapsed_ms === 'number') parts.push(`${t('agent.memory_elapsed')}: ${turn.elapsed_ms / 1000}s`);
  head.textContent = parts.join(' · ');
  head.title = JSON.stringify({ seq: prefix.seq, bytes: prefix.bytes, source: prefix.source,
    sealed: prefix.sealed, unknown_tail: prefix.unknown_tail, context: input.context,
    capacity: terminal?.capacity, usage: terminal?.usage });
  root.appendChild(head);
  root.appendChild(entry('system', `${id}:system`, t('ctxlog.system'), input.system, openKeys).details);
  const checkpoint = input.context?.checkpoint;
  if (checkpoint) {
    const view = entry('checkpoint', `${id}:checkpoint:${checkpoint.id}`, `${t('ctxlog.checkpoint')} — ${checkpoint.through_turn}`, checkpoint.summary, openKeys);
    view.details.dataset.checkpointId = checkpoint.id;
    view.details.title = JSON.stringify(checkpoint);
    root.appendChild(view.details);
  }
  const nativeDelta = input.messages_capture === 'native_delta';
  const captureNote = (kind, value) => {
    const note = document.createElement('p');
    note.className = `ctxlog-meta ctxlog-capture ctxlog-capture--${kind}`;
    note.style.margin = '0'; note.style.overflowWrap = 'anywhere';
    note.textContent = value; root.appendChild(note);
  };
  if (nativeDelta) {
    captureNote('delta', t('ctxlog.native_delta'));
    const logical = input.logical_messages;
    captureNote('logical', t('ctxlog.logical_messages').replace('{count}', String(logical.count))
      .replace('{bytes}', String(logical.utf8_bytes)).replace('{sha256}', logical.sha256));
  }
  if (input.context_capture === 'metadata') captureNote('metadata', t('ctxlog.context_metadata'));
  let number = 0;
  input.messages.forEach((message, index) => {
    const content = message.content, platform = content.startsWith('[platform] ') || content.startsWith('[Multidex tool observation;');
    if (!nativeDelta && message.role === 'user' && !platform) {
      const marker = document.createElement('div');
      marker.className = 'ctxlog-turn'; marker.textContent = `${t('ctxlog.turn')} ${++number}`;
      root.appendChild(marker);
    }
    const role = ['system', 'user', 'assistant'].includes(message.role) ? message.role : 'platform';
    root.appendChild(entry(platform ? 'platform' : role, `${id}:m${index}`, platform ? 'platform' : message.role, content, openKeys).details);
  });
  // Wire attempts stay exact and lazy. The messages above are either the full
  // logical input or an explicitly labelled native delta; retained CLI context
  // remains unknown in both cases.
  const fields = Object.keys(prefix.fields).filter(name => /^dispatch\/\d+$/.test(name)).sort((a, b) => Number(a.split('/')[1]) - Number(b.split('/')[1]));
  fields.push(...['reasoning', 'final'].filter(field => Object.prototype.hasOwnProperty.call(prefix.fields, field)));
  for (const field of fields) {
    const wire = field.startsWith('dispatch/');
    const label = wire ? `${t('ctxlog.applied_input')} · ${field}` : field;
    const view = entry(wire ? 'platform' : 'assistant', `${id}:${callID}:${field}`, label, prefix.fields[field] === 0 ? '' : null, openKeys);
    view.details.dataset.field = field;
    let pending = false, loaded = false;
    const fill = async () => {
      if (!view.details.open || pending || loaded || !current()) return;
      pending = true; view.pre.textContent = t('home.loading');
      try {
        const value = await reader.readField(id, callID, prefix, field, current);
        if (!value || !current() || !view.details.isConnected) return;
        if (!value.observed) throw new Error(t('ctxlog.no_archive'));
        view.pre.textContent = value.text;
        view.size.textContent = `${bytes(value.text)} B`;
        view.excerpt.textContent = value.text.replace(/\s+/g, ' ').slice(0, 96);
        loaded = true;
      } catch (error) { if (current() && view.details.isConnected) view.pre.textContent = error.message; }
      finally { pending = false; }
    };
    view.details.addEventListener('toggle', fill);
    root.appendChild(view.details); hydrate.push(fill);
  }
  return { root, hydrate };
}

function entry(cls, key, label, content, openKeys) {
  const details = document.createElement('details');
  details.className = `ctxlog-entry ctxlog-entry--${cls}`;
  details.dataset.key = key; details.open = openKeys.has(key);
  const summary = document.createElement('summary');
  const badge = document.createElement('span'); badge.className = 'ctxlog-badge'; badge.textContent = label;
  const size = document.createElement('span'); size.className = 'ctxlog-size'; size.textContent = content === null ? '? B' : `${bytes(content)} B`;
  const excerpt = document.createElement('span'); excerpt.className = 'ctxlog-excerpt'; excerpt.textContent = (content || '').replace(/\s+/g, ' ').slice(0, 96);
  summary.append(badge, size, excerpt);
  const pre = document.createElement('pre'); pre.className = 'ctxlog-content'; pre.textContent = content || '';
  details.append(summary, pre);
  return { details, pre, size, excerpt };
}
