import { api } from '../api.js';
import { showToast } from '../components/toast.js';
import { t } from '../i18n.js';
import { esc } from '../util.js';
import { openContextLog } from './context-log.js';
import { renderConversationMemorySettings } from './conversation-memory.js';
import { createSelectPicker } from './select-picker.js';
import { bindProviderOrder } from './provider-order.js';
import { openProfileDialog, openPublisherReauth } from './profile.js';
import { publisherAction, profilePublisherActionText, profilePublisherVisible, profilePublisherConnection, profilePublisherNoteText, publisherStateText, publisherStateWarns } from './publisher-label.js';
import { formatFriendlyError } from './friendly-errors.js';
let providerOrderPending = false;
let providerOrderRequest = null;
let providerOrderReload = null;
let state = null;
let stateRequest = null, stateMode = '';
let owedRequest = null, owedMode = '';
let stateEpoch = 0, searchTimer = 0;
let envExpanded = false;
let hiddenWrite = Promise.resolve(), hiddenRevision = 0;
const modelFormVersions = new WeakMap();
let presetPicker = null, typePicker = null;
function disposePickers() { presetPicker?.dispose(); typePicker?.dispose(); presetPicker = typePicker = null; }

// Openings share one read. A rescan or refresh asked for during a weaker read
// gets its own, after it.
function requestState(mode) {
  if (!stateRequest) {
    stateMode = mode;
    return (stateRequest = loadState(mode).finally(() => { stateRequest = null; }));
  }
  if (!mode || mode === stateMode || stateMode === 'refresh') return stateRequest;
  if (owedMode !== 'refresh') owedMode = mode;
  owedRequest ||= stateRequest.catch(() => {}).then(() => {
    const next = owedMode;
    owedRequest = null; owedMode = '';
    return requestState(next);
  });
  return owedRequest;
}

export async function loadProviderSettings(mode = '') {
  if (providerOrderPending) return;
  try {
    await requestState(mode);
    renderSettings();
  } catch (error) {
    const host = document.getElementById('providerSettings'), problem = formatFriendlyError(error, t);
    if (!host) return;
    if (openProviderForm(host)) { showToast(problem, 'error'); return; }
    disposePickers(); host.textContent = problem;
  }
}

async function loadState(mode = '') {
  if (providerOrderRequest) {
    // Edits, deletions and publisher saves may finish while the order PUT is
    // still pending. Their reload must not publish a pre-commit order over
    // the optimistic one. Share one post-write read with failure recovery;
    // its complete snapshot also preserves concurrent membership changes.
    if (!providerOrderReload) providerOrderReload = providerOrderRequest.catch(() => {}).then(() => readState(mode));
    return providerOrderReload;
  }
  return readState(mode);
}

async function readState(mode = '') {
  const epoch = ++stateEpoch, hiddenEpoch = hiddenRevision;
  const query = mode ? '?' + encodeURIComponent(mode) + '=1' : '';
  try {
    const next = await api('GET', '/api/v1/agent/providers' + query, null, 60_000);
    if (epoch !== stateEpoch) return;
    state = hiddenEpoch === hiddenRevision ? next : {...next, hidden_providers: state.hidden_providers};
    document.dispatchEvent(new CustomEvent('mdx:providers-changed', { detail: state }));
    followSearch();
  } catch (error) { if (epoch === stateEpoch) throw error; }
}

// The host may still be looking for local servers and agents, or checking those
// it knows: take over what it found until that ends or a new read replaces it.
function followSearch() {
  clearTimeout(searchTimer);
  if (!state?.scanning && !state?.checking) return;
  searchTimer = setTimeout(async () => {
    const epoch = stateEpoch;
    try {
      const next = await api('GET', '/api/v1/agent/providers');
      if (epoch !== stateEpoch) return;
      const found = () => JSON.stringify([state.local, state.cli, !!state.scanning]), before = found();
      state = {...state, local: next.local, cli: next.cli, scanning: next.scanning, checking: next.checking};
      if (found() !== before) renderSettings();
    } catch { /* asked again */ }
    if (epoch === stateEpoch) followSearch();
  }, 1000);
}

const PRESETS = [
  { group: 'Cloud', label: 'Anthropic',     cfg: { type: 'anthropic', name: 'Anthropic', base_url: '', model: 'claude-sonnet-5' } },
  { group: 'Cloud', label: 'OpenAI',        cfg: { type: 'openai', name: 'OpenAI', base_url: 'https://api.openai.com/v1', model: '' } },
  { group: 'Cloud', label: 'OpenRouter',    cfg: { type: 'openai', name: 'OpenRouter', base_url: 'https://openrouter.ai/api/v1', model: 'openrouter/auto' } },
  { group: 'Cloud', label: 'Google Gemini', cfg: { type: 'openai', name: 'Google Gemini', base_url: 'https://generativelanguage.googleapis.com/v1beta/openai', model: 'gemini-2.5-flash' } },
  { group: 'Cloud', label: 'Groq',          cfg: { type: 'openai', name: 'Groq', base_url: 'https://api.groq.com/openai/v1', model: 'llama-3.3-70b-versatile' } },
  { group: 'Cloud', label: 'Mistral',       cfg: { type: 'openai', name: 'Mistral', base_url: 'https://api.mistral.ai/v1', model: 'mistral-large-latest' } },
  { group: 'Cloud', label: 'DeepSeek V4',   cfg: { type: 'openai', name: 'DeepSeek', base_url: 'https://api.deepseek.com', model: 'deepseek-v4-flash' } },
  { group: 'Cloud', label: 'GLM (Z.AI)',    cfg: { type: 'openai', name: 'GLM (Z.AI)', base_url: 'https://api.z.ai/api/paas/v4', model: 'glm-5.3' } },
  { group: 'Cloud', label: 'xAI Grok',      cfg: { type: 'openai', name: 'xAI Grok', base_url: 'https://api.x.ai/v1', model: 'grok-4' } },
  { group: 'Cloud', label: 'Together AI',   cfg: { type: 'openai', name: 'Together AI', base_url: 'https://api.together.xyz/v1', model: '' } },
  { group: 'Cloud', label: 'Perplexity',    cfg: { type: 'openai', name: 'Perplexity', base_url: 'https://api.perplexity.ai', model: 'sonar' } },
  { group: 'Local', label: 'Ollama',        cfg: { type: 'ollama', name: 'Ollama', base_url: 'http://127.0.0.1:11434', model: '' } },
  { group: 'Local', label: 'LM Studio',     cfg: { type: 'openai', name: 'LM Studio', base_url: 'http://127.0.0.1:1234/v1', model: '' } },
  { group: 'Local', label: 'Jan',           cfg: { type: 'openai', name: 'Jan', base_url: 'http://127.0.0.1:1337/v1', model: '' } },
  { group: 'Local', label: 'llama.cpp',     cfg: { type: 'openai', name: 'llama.cpp', base_url: 'http://127.0.0.1:8080/v1', model: '' } },
  { group: 'Local', label: 'vLLM',          cfg: { type: 'openai', name: 'vLLM', base_url: 'http://127.0.0.1:8000/v1', model: '' } },
  { group: 'Other', label: 'Custom (OpenAI-compatible)', cfg: { type: 'openai', name: '', base_url: '', model: '' } },
];
// The form being filled in, unless its provider is gone.
function openProviderForm(root) {
  const form = root.querySelector('#agentProvForm');
  if (!form || form.classList.contains('hidden')) return null;
  const id = form.dataset.providerId;
  return !id || [...(state.providers || []), ...(state.locked_providers || [])].some(provider => provider.id === id) ? form : null;
}

function renderSettings() {
  const root = document.getElementById('providerSettings');
  if (!root || !state) return;
  if (root.dataset && root.dataset.envInitialized !== 'true') {
    envExpanded = false;
    root.dataset.envInitialized = 'true';
  }
  // A late answer must not take away what is being typed.
  const previousAuthor = root.querySelector('#agentAuthorName');
  const authorDraft = previousAuthor && typeof previousAuthor.defaultValue === 'string' && !previousAuthor.readOnly && !previousAuthor.disabled &&
    previousAuthor.value !== previousAuthor.defaultValue ? previousAuthor.value : null;
  const authorFocused = previousAuthor && document.activeElement === previousAuthor;
  const presetValue = root.querySelector('#agentPresetSelect')?.value;
  const form = openProviderForm(root);
  const focused = form?.contains(document.activeElement) ? document.activeElement : null;
  if (!form) disposePickers();
  presetPicker?.dispose(); presetPicker = null;
  root.innerHTML = '';

  const idPanel = document.createElement('div');
  idPanel.className = 'panel';
  const fp = state.identity?.fingerprint
    ? `<div class="info-row"><span class="info-label">${t('agent.key', 'Key')}</span><span id="agentAuthorFingerprint" class="agent-fingerprint">${esc(state.identity.fingerprint)}</span></div>`
    : `<div class="info-row"><span class="info-label">${t('agent.key', 'Key')}</span><span id="agentAuthorFingerprint" style="color:var(--danger)">${t('agent.key_unavailable', 'unavailable — building disabled')}</span></div>`;
  idPanel.innerHTML = `
    <div class="agent-settings-heading">${t('agent.identity_title', 'Publisher identity')}</div>
    <div class="settings-desc" style="margin-bottom:10px">${t('agent.identity_desc', 'Generated apps are signed with this name and key')}</div>
    <div class="info-row hidden" id="agentAuthorAccountRow">
      <span class="info-label">${t('agent.author_name', 'Author name')}</span>
      <span class="info-value publisher-name--account" id="agentAuthorAccountValue"></span>
    </div>
    <div class="agent-form" id="agentAuthorForm">
      <label>${t('agent.author_name', 'Author name')}</label>
      <div class="flex gap-2">
        <input type="text" id="agentAuthorName" value="${esc(state.identity?.author_name || '')}">
        <button class="btn btn--sm" id="agentAuthorSave">${t('modal.save', 'Save')}</button>
      </div>
    </div>
    ${fp}
    <div class="agent-publisher" id="agentPublisherAccount"></div>`;
  renderPublisherAccount(idPanel.querySelector('#agentPublisherAccount'), state.identity?.attestation);
  idPanel.querySelector('#agentAuthorSave')?.addEventListener('click', async () => {
    if (state?.identity?.author_name_editable === false || state?.identity?.attestation?.state === 'attested' || publisherAttesting || state?.identity?.attestation?.busy) return;
    try {
      await api('PUT', '/api/v1/agent/identity', { author_name: idPanel.querySelector('#agentAuthorName').value });
      showToast(t('agent.author_saved', 'Author name saved'), 'success');
      await loadState(); renderSettings();
    } catch (e) { showToast(formatFriendlyError(e, t), 'error'); }
  });

  const provPanel = document.createElement('div');
  provPanel.className = 'panel';
  provPanel.innerHTML = `<div class="agent-settings-heading">${t('agent.group_api', 'API providers')}</div><div id="agentProvList"></div>
    <div id="agentProvLockedList" class="agent-provider-locked-list"></div>
    <div class="input-row agent-preset-row">
      <select id="agentPresetSelect"></select>
      <button class="btn btn--sm" id="agentPresetAdd">${t('agent.add', 'Add')}</button>
    </div>
    <div class="agent-form hidden" id="agentProvForm" style="margin-top:12px"></div>`;
  if (form) provPanel.querySelector('#agentProvForm').replaceWith(form);
  root.appendChild(provPanel);
  focused?.focus({preventScroll: true});

  const list = provPanel.querySelector('#agentProvList');
  // Providers kept with a key that cannot be opened on this computer (another
  // computer): listed apart, never reordered.
  const lockedProviders = Array.isArray(state.locked_providers) ? state.locked_providers : [];
  if (!state.providers?.length && !lockedProviders.length) {
    list.innerHTML = `<div class="settings-desc">${t('agent.no_api_providers', 'No API providers configured yet')}</div>`;
  } else {
    state.providers.forEach(p => {
      const row = document.createElement('div');
      row.className = 'agent-provider-row';
      row.dataset.providerId = p.id;
      row.innerHTML = `
        <button type="button" class="agent-prov-drag" aria-label="${esc(t('agent.reorder_provider', 'Drag to reorder; arrow keys also move'))}">&#x2630;</button>
        <div class="agent-provider-info">
          <div class="agent-provider-name">${esc(p.name)} ${p.has_key ? '🔑' : ''}</div>
          <div class="agent-provider-meta">${esc(p.type)}${p.model ? ' · ' + esc(p.model) : ''}${p.base_url ? ' · ' + esc(p.base_url) : ''}</div>
        </div>
        <button class="btn btn--sm agent-prov-edit">${t('agent.edit', 'Edit')}</button>
        <button class="btn btn--sm btn--danger agent-prov-del" title="${t('agent.delete', 'Delete')}" aria-label="${t('agent.delete', 'Delete')}"><svg viewBox="0 0 12 12" width="10" height="10" aria-hidden="true"><path d="M2.5 2.5l7 7M9.5 2.5l-7 7" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg></button>`;
      row.querySelector('.agent-prov-edit').addEventListener('click', () => showProviderForm(provPanel, p));
      row.querySelector('.agent-prov-del').addEventListener('click', async () => {
        if (!confirm(`${t('agent.delete_provider', 'Delete provider')} "${p.name}"?`)) return;
        try {
          await api('DELETE', `/api/v1/agent/providers/${encodeURIComponent(p.id)}`);
          await loadState(); renderSettings();
        } catch (e) { showToast(formatFriendlyError(e, t), 'error'); }
      });
      list.appendChild(row);
    });
  }

  bindProviderOrder(list, {getIDs: () => (state.providers || []).map(provider => provider.id),
    move: moveProviderOrder, busy: () => providerOrderPending,
    label: t('agent.reorder_provider', 'Drag to reorder; arrow keys also move')});
  updateProviderOrderBusy();
  renderLockedProviders(provPanel, lockedProviders);

  const presetSel = provPanel.querySelector('#agentPresetSelect');
  let lastGroup = null;
  let og = null;
  PRESETS.forEach((preset, i) => {
    if (preset.group !== lastGroup) {
      og = document.createElement('optgroup');
      og.label = preset.group;
      presetSel.appendChild(og);
      lastGroup = preset.group;
    }
    const opt = document.createElement('option');
    opt.value = String(i);
    opt.textContent = preset.label;
    og.appendChild(opt);
  });
  if (presetValue && PRESETS[Number(presetValue)]) presetSel.value = presetValue;
  presetPicker = createSelectPicker(presetSel, {label: t('agent.add_provider', 'Add provider')});
  provPanel.querySelector('#agentPresetAdd')?.addEventListener('click', () => {
    const preset = PRESETS[Number(presetSel.value)];
    if (preset) showProviderForm(provPanel, { ...preset.cfg });
  });

  const envPanel = document.createElement('div');
  envPanel.className = 'panel';
  const saved = new Set((state.providers || []).map(provider => provider.base_url));
  const envItems = [
    ...(state.builtin?.variants || []).map(v => ({
      id: `builtin:${v.id}`,
      name: v.label,
      listed: true,
      online: v.state === 'loaded' || Boolean(v.downloaded),
      status: [v.bytes > 0 ? `${(v.bytes / 1e9).toFixed(1)} GB` : '',
        v.state === 'loaded' ? t('agent.model_loaded', 'loaded') : v.downloaded ? t('agent.model_downloaded', 'downloaded') : '',
      ].filter(Boolean).join(' · '),
    })),
    ...(state.local || []).map(l => ({
      // A saved API provider with this address already stands for the server.
      id: l.base_url === state.builtin?.base_url || saved.has(l.base_url) ? '' : `local:${l.id}`,
      name: l.name,
      online: Boolean(l.alive),
      status: l.alive ? t('agent.online', 'online') : t('agent.offline', 'offline'),
    })),
    ...(state.cli || []).filter(a => !a.surface || a.surface === 'cli').map(a => ({
      id: a.supported ? `cli:${a.id}` : '',
      name: a.name,
      online: Boolean(a.detected),
      status: a.detected
        ? (a.version ? `${a.version} · ${t('agent.online', 'online')}` : t('agent.online', 'online'))
        : t('agent.not_found', 'not found'),
    })),
  ];
  const toggleLabel = t('agent.toggle_all_providers', 'Show all providers');
  envPanel.innerHTML = `
    <div class="agent-env-head">
      <div class="agent-settings-heading">${t('agent.env_title', 'Local & CLI providers')}</div>
      <button type="button" class="btn btn--sm agent-env-toggle${envItems.length ? '' : ' hidden'}" id="agentEnvToggle" aria-expanded="${envExpanded}" aria-controls="agentEnvList" aria-label="${esc(toggleLabel)}" title="${esc(toggleLabel)}"><svg viewBox="0 0 12 12" width="12" height="12" aria-hidden="true"><path d="M2.5 4.5L6 8l3.5-3.5" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg></button>
    </div>
    <div class="settings-desc">${t('agent.env_list_hint', 'Checked providers are offered in the list above the chat.')}</div>
    <div id="agentEnvList"></div>
    <button class="btn btn--sm mt-4" id="agentEnvRefresh">${t('modal.refresh', 'Refresh')}</button>`;
  const envList = envPanel.querySelector('#agentEnvList');
  const envToggle = envPanel.querySelector('#agentEnvToggle');
  const paintEnvList = () => {
    const visible = envExpanded ? envItems : envItems.filter(item => item.online || item.listed);
    const hidden = new Set(state.hidden_providers || []), show = t('agent.show_in_list', 'Show in the provider list');
    if (!visible.length && envItems.length && !envExpanded && !state.scanning) {
      envList.innerHTML = `<div class="settings-desc">${esc(t('agent.no_online_local_providers', 'No local or CLI providers online'))}</div>`;
    } else {
      envList.innerHTML = visible.map(item => {
        const text = `<span class="info-label">${esc(item.name)}</span>
         <span class="info-value env-value" style="color:${item.online ? 'var(--success)' : 'var(--muted)'}">${esc(item.status)}</span>`;
        return item.id
          ? `<label class="info-row agent-env-row" title="${esc(show)}">${text}<input type="checkbox" class="agent-env-listed" data-provider-id="${esc(item.id)}" aria-label="${esc(`${item.name}: ${show}`)}"></label>`
          : `<div class="info-row agent-env-row">${text}<span class="agent-env-unlisted"></span></div>`;
      }).join('') + (state.scanning ? `<div class="settings-desc">${esc(t('home.loading', 'Loading...'))}</div>` : '');
      envList.querySelectorAll('.agent-env-listed').forEach(box => {
        // Set, not written into the markup: WebKit may give equal markup the state of the boxes it replaces.
        box.checked = !hidden.has(box.dataset.providerId);
        box.addEventListener('change', () => setProviderShown(box.dataset.providerId, box.checked));
      });
    }
    if (envToggle) envToggle.setAttribute('aria-expanded', String(envExpanded));
  };
  paintEnvList();
  envToggle?.addEventListener('click', () => { envExpanded = !envExpanded; paintEnvList(); });
  root.appendChild(envPanel);
  envPanel.querySelector('#agentEnvRefresh')?.addEventListener('click', () => void loadProviderSettings('refresh'));

  renderConversationMemorySettings(root);
  root.appendChild(idPanel);
  const newAuthor = idPanel.querySelector('#agentAuthorName');
  if (newAuthor && !newAuthor.disabled && !newAuthor.readOnly) {
    if (authorDraft !== null) newAuthor.value = authorDraft;
    if (authorFocused) {
      newAuthor.focus({ preventScroll: true });
      newAuthor.setSelectionRange?.(previousAuthor.selectionStart, previousAuthor.selectionEnd);
    }
  }
  const ctxPanel = document.createElement('div');
  ctxPanel.className = 'panel';
  ctxPanel.innerHTML = `
    <div class="agent-settings-heading">${t('settings.context_log', 'Agent context log')}</div>
    <div class="settings-desc" style="margin-bottom:10px">${t('settings.context_log_desc', 'The exact conversation context the model receives, message by message')}</div>
    <button class="btn btn--sm" id="agentCtxLogOpen">${t('settings.context_log_open', 'Open')}</button>`;
  root.appendChild(ctxPanel);
  ctxPanel.querySelector('#agentCtxLogOpen')?.addEventListener('click', openContextLog);
}

function publishHidden(ids) {
  state = {...state, hidden_providers: ids};
  document.getElementById('agentEnvList')?.querySelectorAll('.agent-env-listed').forEach(box => { box.checked = !ids.includes(box.dataset.providerId); });
  document.dispatchEvent(new CustomEvent('mdx:providers-changed', {detail: {hidden_providers_only: true, hidden_providers: ids}}));
}

// The list follows the click; the writes go one by one, and the last answer decides.
function setProviderShown(id, shown) {
  const rest = (state.hidden_providers || []).filter(item => item !== id), revision = ++hiddenRevision;
  publishHidden(shown ? rest : [...rest, id]);
  hiddenWrite = hiddenWrite.then(() => api('PUT', '/api/v1/agent/provider-visibility', {id, shown})).then(saved => {
    if (revision === hiddenRevision) publishHidden(saved.hidden_providers || []);
  }).catch(async error => {
    showToast(formatFriendlyError(error, t), 'error');
    // The change may have been saved before the answer was lost: read it back.
    try { await loadState(); renderSettings(); } catch { /* the next opening of the settings reads it */ }
  });
}

// A locked provider keeps its place in the file until its key is entered
// again (Upsert with its id replaces the locked value) or Settings → Security
// forgets it.
function lockedReason(reason) {
  if (reason === 'locked') return t('agent.locked_store', 'Key store locked');
  if (reason === 'damaged') return t('agent.locked_damaged', 'Key damaged — enter it again');
  return t('agent.locked_enter_again', 'Enter the key again');
}

function renderLockedProviders(panel, providers) {
  const host = panel.querySelector('#agentProvLockedList');
  if (!host) return;
  for (const provider of providers) {
    const row = document.createElement('div');
    row.className = 'agent-provider-row agent-provider-row--locked';
    row.dataset.lockedProviderId = provider.id;
    row.dataset.lockedReason = provider.reason || '';
    row.innerHTML = `
      <span class="agent-prov-drag" aria-hidden="true">&#x2630;</span>
      <div class="agent-provider-info">
        <div class="agent-provider-name">${esc(provider.name)}</div>
        <div class="agent-provider-meta">${esc(provider.type)}${provider.model ? ' · ' + esc(provider.model) : ''}${provider.base_url ? ' · ' + esc(provider.base_url) : ''}</div>
        <div class="agent-provider-locked"><span class="agent-provider-locked-text">${esc(lockedReason(provider.reason))}</span></div>
      </div>
      <button type="button" class="btn btn--sm agent-prov-enter">${esc(t('agent.enter_key', 'Enter key'))}</button>`;
    const enter = row.querySelector('.agent-prov-enter');
    enter.disabled = provider.reason === 'locked';
    enter.addEventListener('click', () => showProviderForm(panel, {
      id: provider.id, type: provider.type, name: provider.name, base_url: provider.base_url || '', model: provider.model || '', locked: true,
    }));
    host.appendChild(row);
  }
  // The rows above end on fractions of a pixel; the locked rows start on a
  // whole one, so their labels and buttons are drawn crisp (security.css).
  if (providers.length) requestAnimationFrame(() => {
    if (!host.isConnected || !host.getClientRects().length) return;
    host.style.marginTop = '';
    const top = host.getBoundingClientRect().top, fraction = top - Math.floor(top);
    if (fraction > 0.001 && fraction < 0.999) host.style.marginTop = `${1 - fraction}px`;
  });
}

function updateProviderOrderBusy() {
  const list = document.getElementById('agentProvList');
  if (!list) return;
  list.setAttribute('aria-busy', String(providerOrderPending));
  list.querySelectorAll('.agent-prov-drag').forEach(handle => { handle.disabled = providerOrderPending; });
}

function applyProviderOrder(ids) {
  const positions = new Map(ids.map((id, index) => [id, index]));
  state = {...state, providers: [...state.providers].sort((a, b) =>
    (positions.get(a.id) ?? ids.length) - (positions.get(b.id) ?? ids.length))};
  const list = document.getElementById('agentProvList');
  const rows = new Map([...list.querySelectorAll('.agent-provider-row')].map(row => [row.dataset.providerId, row]));
  state.providers.forEach(provider => { if (rows.has(provider.id)) list.appendChild(rows.get(provider.id)); });
  document.dispatchEvent(new CustomEvent('mdx:providers-changed', {
    detail: {provider_order_only: true, provider_order: state.providers.map(provider => provider.id)},
  }));
}

async function moveProviderOrder(ids, focusedID) {
  if (providerOrderPending) return;
  const expected = state.providers.map(provider => provider.id);
  if (ids.every((id, index) => id === expected[index])) return;
  ++stateEpoch; // An older settings read cannot put the dragged rows back.
  providerOrderPending = true;
  applyProviderOrder(ids);
  updateProviderOrderBusy();
  try {
    providerOrderRequest = api('PUT', '/api/v1/agent/provider-order', {ids, expected_ids: expected});
    await providerOrderRequest;
    providerOrderRequest = null;
    // Keep the reorder controls fenced until an already-queued snapshot has
    // settled, but let later mutations start their own newer, epoch-fenced
    // read instead of joining a snapshot taken before they were saved.
    if (providerOrderReload) {
      try { await providerOrderReload; } catch { /* the requesting save reports its read error */ }
    }
  } catch (error) {
    providerOrderRequest = null;
    applyProviderOrder(expected);
    showToast(formatFriendlyError(error, t), 'error');
    // A timeout can mean the order was saved. Read it back once; never replay
    // the write blindly or overwrite a concurrent window's provider changes.
    try { await (providerOrderReload || loadState()); renderSettings(); } catch { /* next settings open reconciles */ }
  } finally {
    providerOrderRequest = null;
    providerOrderReload = null;
    providerOrderPending = false;
    updateProviderOrderBusy();
    const row = [...(document.getElementById('agentProvList')?.querySelectorAll('.agent-provider-row') || [])]
      .find(item => item.dataset.providerId === focusedID);
    row?.querySelector('.agent-prov-drag')?.focus();
  }
}

function showProviderForm(panel, cfg) {
  typePicker?.dispose(); typePicker = null;
  const form = panel.querySelector('#agentProvForm');
  const formVersion = (modelFormVersions.get(form) || 0) + 1;
  modelFormVersions.set(form, formVersion);
  const isCurrentForm = () => form.isConnected && modelFormVersions.get(form) === formVersion;
  form.classList.remove('hidden');
  form.dataset.providerId = cfg.id || '';
  const headerKeys = cfg.header_keys || [];
  const timeoutMinutes = cfg.timeout_seconds
    ? Number((Number(cfg.timeout_seconds) / 60).toFixed(2))
    : '';
  const headersHint = headerKeys.length
    ? `${t('agent.headers_set', 'set:')} ${headerKeys.join(', ')} — ${t('agent.headers_keep', 'leave empty to keep, "-" to clear')}`
    : t('agent.headers_hint', 'Header: value — one per line (Azure api-key, OpenRouter X-Title, ...)');
  form.innerHTML = `
    <label>${t('agent.f_type', 'Type')}</label>
    <select id="apType">
      <option value="anthropic" ${cfg.type === 'anthropic' ? 'selected' : ''}>Anthropic</option>
      <option value="openai" ${cfg.type === 'openai' ? 'selected' : ''}>OpenAI-compatible</option>
      <option value="ollama" ${cfg.type === 'ollama' ? 'selected' : ''}>Ollama</option>
    </select>
    <label>${t('agent.f_name', 'Name')}</label>
    <input type="text" id="apName" value="${esc(cfg.name || '')}" placeholder="${t('agent.f_name_ph', 'My provider')}">
    <label>Base URL ${cfg.type === 'anthropic' ? t('agent.f_optional', '(optional)') : ''}</label>
    <input type="url" id="apBase" value="${esc(cfg.base_url || '')}" placeholder="https://api.openai.com/v1">
    <label>${t('agent.f_key', 'API key')} <span id="apKeyHint"></span></label>
    <input type="password" id="apKey" value="" autocomplete="new-password">
    <label class="agent-model-label"><span>${t('agent.f_model', 'Model')}</span><button type="button" class="agent-model-load" id="apModelsLoad">${t('agent.load_models', 'Load models')}</button></label>
    <input type="text" id="apModel" list="apModelOptions" value="${esc(cfg.model || '')}" placeholder="${t('agent.f_model_ph', 'Choose or enter model id')}" autocomplete="off">
    <datalist id="apModelOptions"></datalist>
    <div class="settings-desc hidden" id="apModelsStatus"></div>
    <details class="agent-provider-advanced" ${(cfg.max_tokens || cfg.timeout_seconds || headerKeys.length) ? 'open' : ''}>
      <summary>${t('agent.advanced', 'Advanced — generation limits & headers')}</summary>
      <div class="agent-provider-advanced-body">
        <label>${t('agent.max_tokens', 'Max output tokens')}</label>
        <input type="number" id="apMaxTokens" min="1" max="1000000" step="1" value="${esc(cfg.max_tokens || '')}" placeholder="${t('agent.provider_default', 'Provider default')}">
        <div class="settings-desc">${t('agent.max_tokens_desc', 'Caps one model response. Leave empty to use the provider default.')}</div>
        <label>${t('agent.timeout', 'Model call timeout (minutes)')}</label>
        <input type="number" id="apTimeout" min="1" max="240" step="1" value="${esc(timeoutMinutes)}" placeholder="${t('agent.timeout_ph', 'No limit — hold while the model streams')}">
        <div class="settings-desc">${t('agent.timeout_desc', 'Optional limit for one model call; when it is reached, the call ends with an error. Empty = no limit: the call is held open for as long as the model needs, even through long silent thinking or prompt processing.')}</div>
        <label>${t('agent.headers', 'Extra headers')}</label>
        <textarea id="apHeaders" rows="2" style="font-size:12px;font-family:'IBM Plex Mono',monospace" placeholder="${esc(headersHint)}"></textarea>
      </div>
    </details>
    <div class="agent-form-actions">
      <button class="btn btn--sm" id="apCancel">${t('modal.cancel', 'Cancel')}</button>
      <button class="btn btn--sm btn--success" id="apSave">${t('modal.save', 'Save')}</button>
    </div>`;

  typePicker = createSelectPicker(form.querySelector('#apType'), {label: t('agent.f_type', 'Type')});
  // The host keeps the saved key and headers for their own server only.
  const savedServer = providerServer(cfg.type, cfg.base_url);
  const showKeyHint = () => {
    const moved = (cfg.has_key || headerKeys.length > 0) && savedServer !== providerServer(form.querySelector('#apType').value, form.querySelector('#apBase').value);
    form.querySelector('#apKeyHint').textContent = cfg.locked ? t('agent.f_key_again', '(enter it again: the saved key and headers do not open on this computer)')
      : moved ? t('agent.f_key_moved', '(enter it again: the saved key and headers belong to the previous address)')
      : cfg.id ? t('agent.f_key_keep', '(leave empty to keep current)') : t('agent.f_key_local', '(empty for local servers)');
  };
  showKeyHint();
  form.querySelector('#apBase').addEventListener('input', showKeyHint);
  form.querySelector('#apType').addEventListener('change', showKeyHint);
  let modelProbe = 0;
  const loadProviderModels = async (manual = false) => {
    if (!isCurrentForm()) return;
    const type = form.querySelector('#apType').value;
    const baseURL = form.querySelector('#apBase').value.trim();
    const apiKey = form.querySelector('#apKey').value;
    const status = form.querySelector('#apModelsStatus');
    if ((type === 'openai' || type === 'ollama') && !baseURL) {
      if (manual) showToast(t('agent.enter_base_first', 'Enter Base URL first'), 'warning');
      return;
    }
    if (type === 'anthropic' && !apiKey && !cfg.id) {
      if (manual) showToast(t('agent.enter_key_first', 'Enter API key first'), 'warning');
      return;
    }
    const probe = ++modelProbe;
    status.textContent = t('agent.loading_models', 'Loading models…');
    status.classList.remove('hidden');
    form.querySelector('#apModelsLoad').disabled = true;
    try {
      const res = await api('POST', '/api/v1/agent/models', {
        id: cfg.id || '',
        type,
        base_url: baseURL,
        api_key: apiKey,
        extra_headers: parseHeadersInput(form.querySelector('#apHeaders').value),
      }, 60_000);
      if (probe !== modelProbe || !isCurrentForm()) return;
      const models = (res.models || []).filter(Boolean);
      const options = form.querySelector('#apModelOptions');
      options.innerHTML = '';
      models.forEach(model => {
        const option = document.createElement('option');
        option.value = model;
        options.appendChild(option);
      });
      status.textContent = models.length
        ? `${models.length} ${t('agent.models_available', 'models available — choose from the field or enter an ID manually')}`
        : t('agent.models_none', 'Provider returned no models — enter the model ID manually');
    } catch (e) {
      if (probe !== modelProbe || !isCurrentForm()) return;
      const friendly = formatFriendlyError(e, t);
      status.textContent = `${t('agent.models_error', 'Could not load models:')} ${friendly}. ${t('agent.models_manual', 'Manual model ID is still available.')}`;
      if (manual) showToast(`Models: ${friendly}`, 'error');
    } finally {
      if (probe === modelProbe && isCurrentForm()) form.querySelector('#apModelsLoad').disabled = false;
    }
  };
  let modelLoadTimer = 0;
  const scheduleModelLoad = () => {
    clearTimeout(modelLoadTimer);
    modelLoadTimer = setTimeout(() => loadProviderModels(false), 350);
  };
  form.querySelector('#apModelsLoad').addEventListener('click', () => loadProviderModels(true));
  form.querySelector('#apBase').addEventListener('change', scheduleModelLoad);
  form.querySelector('#apBase').addEventListener('blur', scheduleModelLoad);
  form.querySelector('#apKey').addEventListener('change', scheduleModelLoad);
  form.querySelector('#apHeaders').addEventListener('change', scheduleModelLoad);
  form.querySelector('#apType').addEventListener('change', scheduleModelLoad);
  // A locked provider has no key to ask for models with until it is entered.
  if (!cfg.locked && ((cfg.type === 'anthropic' && cfg.id) || cfg.base_url)) setTimeout(() => loadProviderModels(false), 0);
  if (cfg.locked) form.querySelector('#apKey').focus({preventScroll: true});

  form.querySelector('#apCancel').addEventListener('click', () => { typePicker?.close(); form.classList.add('hidden'); });
  const saveProvider = form.querySelector('#apSave');
  saveProvider.addEventListener('click', async () => {
    if (saveProvider.disabled || !isCurrentForm()) return;
    saveProvider.disabled = true;
    try {
      const maxTokensRaw = form.querySelector('#apMaxTokens').value.trim();
      const timeoutRaw = form.querySelector('#apTimeout').value.trim();
      const maxTokens = maxTokensRaw ? Number(maxTokensRaw) : 0;
      const timeoutMinutesValue = timeoutRaw ? Number(timeoutRaw) : 0;
      if ((maxTokensRaw && maxTokens < 1) || !Number.isInteger(maxTokens) || maxTokens > 1_000_000) {
        throw new Error(t('agent.err_max_tokens', 'Max output tokens must be a whole number from 1 to 1000000, or empty'));
      }
      if ((timeoutRaw && timeoutMinutesValue < 1) || !Number.isFinite(timeoutMinutesValue) || timeoutMinutesValue > 240) {
        throw new Error(t('agent.err_timeout', 'Turn timeout must be between 1 and 240 minutes, or empty'));
      }
      if (cfg.locked && !form.querySelector('#apKey').value && !parseHeadersInput(form.querySelector('#apHeaders').value)) {
        throw new Error(t('agent.enter_key_first', 'Enter API key first'));
      }
      await api('PUT', '/api/v1/agent/providers', {
        id: cfg.id || '',
        type: form.querySelector('#apType').value,
        name: form.querySelector('#apName').value.trim(),
        base_url: form.querySelector('#apBase').value.trim(),
        api_key: form.querySelector('#apKey').value,
        model: form.querySelector('#apModel').value.trim(),
        max_tokens: maxTokens,
        timeout_seconds: Math.round(timeoutMinutesValue * 60),
        extra_headers: parseHeadersInput(form.querySelector('#apHeaders').value),
      });
      if (!isCurrentForm()) return;
      showToast(t('agent.provider_saved', 'Provider saved'), 'success');
      typePicker?.close();
      form.classList.add('hidden');
      await loadState();
      renderSettings();

    } catch (e) { showToast(formatFriendlyError(e, t), 'error'); }
    finally { saveProvider.disabled = false; }
  });
}

function providerServer(type, base) {
  const address = (base || '').trim() || (type === 'anthropic' ? 'https://api.anthropic.com' : '');
  try { return new URL(address).origin; } catch { return address; }
}

function parseHeadersInput(text) {
  const trimmed = (text || '').trim();
  if (!trimmed) return null;
  if (trimmed === '-') return {};
  const out = {};
  trimmed.split('\n').forEach(line => {
    const i = line.indexOf(':');
    if (i > 0) {
      const k = line.slice(0, i).trim();
      const v = line.slice(i + 1).trim();
      if (k && v) out[k] = v;
    }
  });
  return Object.keys(out).length ? out : null;
}

document.addEventListener('mdx:lang-changed', () => { if (state) renderSettings(); });

// ── Publisher account ───────────────────────────────────────────────────────

// The connection row disappears once linked; the account becomes the immutable
// displayed author. Update only identity controls, never a provider form.
let publisherAttesting = false;

function renderPublisherAccount(host, view) {
  if (!host) return;
  const current = view || {};
  const identity = state?.identity;
  const previousFingerprint = identity?.fingerprint;
  if (identity) {
    if (typeof identity.local_author_name !== 'string' && typeof identity.author_name === 'string' && !identity.author_name.startsWith('@')) identity.local_author_name = identity.author_name;
    if (typeof current.fingerprint === 'string') identity.fingerprint = current.fingerprint;
    else if (current.state === 'key_unavailable') identity.fingerprint = '';
    if (typeof current.local_author_name === 'string') identity.local_author_name = current.local_author_name;
  }
  const keyChanged = Boolean(previousFingerprint && identity?.fingerprint && previousFingerprint !== identity.fingerprint);
  const busyNow = publisherAttesting || Boolean(current.busy);
  const attested = Boolean(current.state === 'attested' && current.username);
  const locked = attested || state?.identity?.author_name_editable === false;
  const name = host.parentNode?.querySelector('#agentAuthorName');
  const authorForm = host.parentNode?.querySelector('#agentAuthorForm');
  const accountRow = host.parentNode?.querySelector('#agentAuthorAccountRow');
  const accountValue = host.parentNode?.querySelector('#agentAuthorAccountValue');
  const save = host.parentNode?.querySelector('#agentAuthorSave');
  const fingerprint = host.parentNode?.querySelector('#agentAuthorFingerprint');
  if (fingerprint) {
    fingerprint.textContent = identity?.fingerprint || t('agent.key_unavailable', 'unavailable — building disabled');
    fingerprint.style.color = identity?.fingerprint ? '' : 'var(--danger)';
  }
  if (name) {
    const wasLinked = name.readOnly;
    name.readOnly = locked;
    name.disabled = locked || busyNow;
    if (attested) {
      name.value = publisherStateText(t, { ...current, busy: false });
      if (identity) identity.author_name = name.value;
    } else if (wasLinked || keyChanged) {
      const fallback = state?.identity?.local_author_name ?? state?.identity?.author_name ?? '';
      name.value = String(fallback).startsWith('@') ? '' : fallback;
      if (identity) identity.author_name = name.value;
    }
  }
  authorForm?.classList.toggle('hidden', locked);
  accountRow?.classList.toggle('hidden', !locked);
  if (accountValue) {
    accountValue.textContent = name?.value || identity?.author_name || '';
  }
  if (save) {
    save.classList.toggle('hidden', locked);
    save.disabled = locked || busyNow;
  }
  const connection = profilePublisherConnection(current);
  const warns = publisherStateWarns(connection) || publisherStateWarns(current);
  const note = profilePublisherNoteText(t, {...current,busy:busyNow});
  const visible = profilePublisherVisible(current);
  const action = visible ? publisherAction({ ...connection, busy: false }, true) : '';
  host.dataset.publisherState = current.state || 'local';
  host.classList.toggle('hidden', !visible && !(attested && note));
  if (!visible) {
    host.innerHTML = attested && note ? `<div class="agent-publisher-note agent-publisher-note--warn" role="status">${esc(note)}</div>` : '';
    return;
  }
  host.innerHTML = `
    <div class="info-row agent-publisher-row">
      <span class="info-label">${esc(current.account_matches === false ? t('publisher.label', 'Publisher') : t('publisher.local', 'Local publisher'))}</span>
      <span class="info-value agent-publisher-value">${esc(busyNow ? t('publisher.connecting', 'Connecting…') : '')}</span>
    </div>
    ${note || action ? `<div class="agent-publisher-foot">
      <span class="agent-publisher-note${warns ? ' agent-publisher-note--warn' : ''}">${esc(note)}</span>
      ${action ? `<button type="button" class="btn btn--sm agent-publisher-action" data-action="publisher-${action}"${busyNow ? ' disabled' : ''}>${esc(profilePublisherActionText(t, action))}</button>` : ''}
    </div>` : ''}`;
  host.querySelector('.agent-publisher-action')?.addEventListener('click', event => {
    if (publisherAttesting || state?.identity?.attestation?.busy) return;
    if (action === 'reauth') { openPublisherReauth(event.currentTarget); return; }
    void attestPublisher(host);
  });
}

async function attestPublisher(host) {
  if (publisherAttesting || state?.identity?.attestation?.busy || !profilePublisherVisible(state?.identity?.attestation)) return;
  publisherAttesting = true;
  renderPublisherAccount(host, state?.identity?.attestation);
  try {
    const view = await api('POST', '/api/v1/profile/publisher', null, 60_000);
    if (state?.identity) {
      state.identity.attestation = view;
      state.identity.author_name_editable = !(view?.state === 'attested' && view.username);
    }
    if (view?.error_code === 'not_signed_in') {
      showToast(t('publisher.not_signed_in', 'Sign in to Quardexus ID first'), 'info');
      openProfileDialog(host.querySelector('.agent-publisher-action'));
    }
  } catch (error) {
    showToast(formatFriendlyError(error, t), 'error');
  } finally {
    publisherAttesting = false;
    renderPublisherAccount(host, state?.identity?.attestation);
  }
}

// profile.js owns the publisher_attestation event and passes it on to the
// document, so these settings open no event stream of their own.
document.addEventListener('mdx:publisher-attestation', event => {
  const payload = event.detail;
  if (!state?.identity || !payload || typeof payload !== 'object') return;
  state.identity.attestation = payload;
  state.identity.author_name_editable = !(payload.state === 'attested' && payload.username);
  renderPublisherAccount(document.getElementById('agentPublisherAccount'), payload);
});
