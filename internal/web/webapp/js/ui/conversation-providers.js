import { api } from '../api.js';
import { t } from '../i18n.js';
import { createEffortSelect, resolveConversationEffort } from './conversation-effort.js';
import { createConversationModelCatalog } from './conversation-model-catalog.js';
import { createSelectPicker } from './select-picker.js';
import { confirmDialog } from './confirm-dialog.js';
import { formatBuiltinFailure, formatFriendlyError } from './friendly-errors.js';

const sizeGB = bytes => `${(bytes / 1e9).toFixed(1)} GB`;
const storageRead = key => { try { return localStorage.getItem(key); } catch { return null; } };
const storageGet = key => storageRead(key) || '';
const storageSet = (key, value) => { try { localStorage.setItem(key, value); } catch { /* optional preference */ } };
// Bonsai 2 left the list; its saved routes run on Bonsai 2.5 PQ2, the build that replaced it.
const replacedProviders = new Map([['builtin:v2_pq2', 'builtin:v25_pq2']]);
export const currentProviderID = id => replacedProviders.get(String(id || '')) || String(id || '');

// Claude's literal `default` clears a native override; omitting --model keeps
// the CLI's own selection. Offer the latter once, while preserving explicit
// saved aliases under a distinct label instead of silently changing a route.
export function conversationModelChoices(provider, catalog, selected = '', translate = t) {
  const models = [...new Set((catalog?.models || []).filter(model => typeof model === 'string' && model &&
    (provider !== 'cli:claude' || model !== 'default' || selected === 'default')))];
  if (selected && !models.includes(selected)) models.push(selected);
  return models.map(value => ({value, label: provider === 'cli:claude' && value === 'default'
    ? translate('agent.claude_account_model', 'Claude account default (saved)') : value}));
}

// Presentation metadata only. No conversation, provider execution or prompt policy.
// An entry the user left out of the lists is marked hidden: it is still known,
// so a conversation that uses it goes on, but it is not offered.
export function conversationProviderGroups(state, translate = t) {
  const builtin = state?.builtin, left = new Set(state?.hidden_providers || []);
  const offered = entries => left.size ? entries.map(entry => left.has(entry.id) ? {...entry, hidden: true} : entry) : entries;
  const internal = (builtin?.variants || []).map(v => ({
    id: `builtin:${v.id}`, label: v.bytes > 0 ? `${v.label} (${sizeGB(v.bytes)})` : v.label,
    shortLabel: v.label, variant: v.id, builtin: true, meta: v,
  }));
  if (builtin && !internal.length) internal.push({id: `builtin:${builtin.id || 'bonsai'}`, label: builtin.name || 'Bonsai 27B', builtin: true, meta: builtin});
  const providers = (state?.providers || []).map(p => ({id: `api:${p.id}`, label: p.name, models: true, meta: p}));
  for (const local of state?.local || []) {
    if (local.alive && local.base_url !== builtin?.base_url && !providers.some(p => p.meta.base_url === local.base_url)) {
      providers.push({id: `local:${local.id}`, label: local.name, models: true, meta: local});
    }
  }
  const agents = (state?.cli || []).filter(a => a.detected && a.supported && (!a.surface || a.surface === 'cli')).map(a => {
    const name = a.name.replace(/\s+CLI\s*$/i, '');
    return {id: `cli:${a.id}`, label: `${name}${a.version ? ' ' + a.version : ''} · CLI`,
      shortLabel: `${name} · CLI`,
      models: Boolean(a.models_supported ?? ['codex', 'claude', 'agy'].includes(a.id)), meta: a};
  });
  const devices = (state?.devices || []).map(({id, name, device, online, model}) => ({
    id, label: `${name} · ${device}`, unavailable: !online,
    models: !String(model?.route).startsWith('builtin:'), meta: {device, route: model?.route},
  }));
  return [
    {label: translate('agent.builtin', 'Internal'), entries: offered(internal)},
    {label: translate('agent.group_api', 'API providers'), entries: offered(providers)},
    {label: 'CLI · Terminal', entries: offered(agents)},
    ...(devices.length ? [{label: translate('agent.group_devices', 'Other devices'), entries: devices}] : []),
  ];
}

// A single projection for the old native button's label, progress and action.
// While another variant owns a native operation (download, load, recovery,
// probe or unload) the button shows that variant's own progress exactly as if
// it were selected. In-flight downloads, loads, probes and recoveries remain
// clickable so the user can open a confirmation dialog to stop them and shut
// down the built-in engine; `busy` stays true so cache deletion, auto-load and
// fast polling still respect active work.
export function conversationBuiltinView(status, variantID) {
  return builtinVariantView(status, variantID, true);
}

const BUSY_STATES = ['downloading', 'queued', 'loading', 'recovering'];

function builtinVariantView(status, variantID, follow) {
  const variants = status?.variants || [];
  const variant = variants.find(v => v.id === variantID) || (!variantID ? variants[0] : null);
  const running = variants.filter(v => v.recovery?.outcome === 'running');
  const selfBusy = !!variant && (running.includes(variant) || variant.probing || variant.unloading || BUSY_STATES.includes(variant.state));
  const recovery = running.find(v => v.recovery.phase === 'restart_reinit') || running.find(v => v === variant) || (selfBusy ? null : running[0]);
  // Failure details are separate from the action/progress label: recovery can
  // still be running, and a dead page must not erase the reason for its exit.
  const error = (!status?.alive ? status?.error : '') || variant?.error ||
    (variant?.recovery?.outcome === 'failed' ? variant.recovery.error : '') ||
    ((!variant || variant.active) ? status?.error : '') || '';
  const view = {state: 'idle', text: '', progress: 0, disabled: false, busy: false, action: '', stopKind: '', title: error, error};
  const busy = (text, progress = 0, {stopKind = ''} = {}) => ({
    ...view, state: 'loading', text, progress, busy: true,
    disabled: !stopKind, action: stopKind ? 'stop' : '', stopKind,
    title: error || (stopKind ? t(stopKind === 'download' ? 'agent.stop_download_hint' : 'agent.stop_engine_hint') : ''),
  });
  const pct = v => Math.max(0, Math.min(100, Math.round((Number(v?.progress) || 0) * 100)));
  // The owner's own projection never redirects again.
  const owner = other => follow ? builtinVariantView(status, other.id, false) : busy(t('agent.builtin_wait'), 0, {stopKind: 'download'});
  if (recovery && recovery !== variant) return owner(recovery);
  if (recovery) {
    const downloading = recovery.recovery.phase !== 'restart_reinit' && recovery.state === 'downloading';
    const key = recovery.recovery.phase === 'restart_reinit' ? 'agent.initializing'
      : recovery.repairing && recovery.state === 'downloading' ? 'agent.repairing_shard'
      : recovery.state === 'downloading' ? 'agent.downloading' : 'agent.builtin_loading';
    return busy(`${t(key)} ${pct(recovery)}%`, pct(recovery), {stopKind: downloading ? 'download' : 'engine'});
  }
  // A build without the engine (development builds only) has no built-in
  // model at all: say so instead of offering a start that cannot succeed.
  if (!status?.alive) return status?.transport === 'absent'
    ? {...view, state: 'offline', text: t('agent.builtin_absent'), action: 'absent'}
    : {...view, state: error ? 'error' : 'idle', text: t(error ? 'agent.builtin_recovery_manual_retry' : 'agent.start_engine'), action: 'engine'};
  if (variant?.probing) return busy(t('agent.initializing'), 0, {stopKind: 'engine'});
  if (variant?.unloading) return busy(t('agent.unloading'));
  const current = variant || status;
  if (!BUSY_STATES.includes(current.state)) {
    const others = variants.filter(v => v !== variant && (v.probing || v.unloading || ['downloading', 'loading'].includes(v.state)));
    const other = others.find(v => v.active) || others[0];
    if (other) return owner(other);
  }
  switch (current.state) {
    case 'loaded': return {...view, state: 'loaded', text: `✓ ${current.label || current.model || 'bonsai-27b'}`,
      disabled: !variant, action: variant ? 'unload' : '', title: variant ? t('agent.unload_hint') : ''};
    case 'downloading': return busy(!pct(current) && !(current.loaded_bytes > 0)
      ? t('agent.checking_cache') : `${t('agent.downloading')} ${pct(current)}%`, pct(current), {stopKind: 'download'});
    case 'queued': case 'loading': case 'recovering': return busy(`${t(variant ? 'agent.builtin_loading' : 'agent.downloading')} ${pct(current)}%`, pct(current), {stopKind: variant ? 'engine' : 'download'});
    case 'downloaded': return {...view, text: t('agent.load_model'), action: variant ? 'load' : 'download'};
    case 'error': return {...view, state: 'error', text: t(current.downloaded ? 'agent.builtin_retry_load' : 'agent.builtin_retry'), action: variant && current.downloaded ? 'load' : 'download'};
    default: return {...view, text: variant ? `${t('agent.download')}${variant.bytes > 0 ? ' (' + sizeGB(variant.bytes) + ')' : ''}` : t('agent.download_27b'), action: 'download'};
  }
}

export function initConversationProviders({onIntent = () => {}, onChange = () => {}, onError = () => {}, onBuiltinStatus = () => {}, onEffortAdjusted = () => {}} = {}) {
  const el = id => document.getElementById(id);
  const select = el('agentProviderSelect'), models = el('agentModelSelect');
  const display = el('agentProviderDisplay'), label = el('agentProviderDisplayLabel');
  const list = el('agentProviderList'), picker = el('agentProviderPicker'), button = el('agentBuiltinDownload');
  const buttonLabel = el('agentBuiltinDownloadLabel');
  const buttonTrack = buttonLabel?.parentNode?.classList?.contains('agent-builtin-download-track') ? buttonLabel.parentNode : null;
  const buttonViewport = buttonTrack?.parentNode?.classList?.contains('agent-builtin-download-viewport') ? buttonTrack.parentNode : null;
  const deleteButton = el('agentBuiltinDelete');
  let state = null, selection = {provider: currentProviderID(storageGet('agent-provider')), model: '', effort: ''}, effortCatalog = null, exactModel = false;
  let pendingModelChoice = '', inheritedModelCandidate = '';
  // A remembered effort whose model's facts are not known yet (a model picked
  // from the early names list, a provider chosen before its facts arrive, a
  // failed probe) waits for them before it is applied or reset:
  // {provider, model, ready, facts}. The wait survives refreshes of that same
  // route (focus, language, provider snapshots) and the chat a send creates
  // from the new-chat composer, and ends with any other route or once it is
  // settled.
  let pendingEffort = null;
  let groups = [], disposed = false, disabled = false, visible = true, builtinWatch = false, loadFailed = false;
  let revision = 0, routeRevision = 0, refreshRevision = 0, nativeRevision = 0, refreshRequest = null, nativeRequest = null, timer = 0;
  let readTimer = 0, readFailures = 0;
  let command = null, waiting = null, autoLoad = null, queuedLoad = null, confirmingAction = false;
  let nativeReadError = '', lastNativeStatusError = '', lastNativeReadError = '';
  let lastButtonText = '', marqueeActive = false, marqueeDistance = 0, marqueeFrame = 0;
  const nativeCommandErrors = new Map();
  const catalogs = createConversationModelCatalog({api}), providerDefinitions = new Map(), removers = [], reported = new Set();
  const modelPicker = createSelectPicker(models, {label: t('agent.model', 'Model')});
  let providerMarkup = '', modelMarkup = '';
  let providerOrderRevision = 0, latestProviderOrder = null;
  let hiddenRevision = 0, latestHidden = null, listedHidden = '';
  const entries = () => groups.flatMap(g => g.entries);
  const current = () => entries().find(e => e.id === selection.provider);
  const shouldPollNative = () => !disposed && (builtinWatch || (visible && !!current()?.builtin));
  const getSelection = () => ({...selection});
  const notify = (user = false) => { if (!disposed) onChange(getSelection(), {user}); };
  const report = error => { if (!disposed) onError(error instanceof Error ? error : new Error(String(error))); };
  const effortKey = () => `agent-effort:${encodeURIComponent(selection.provider)}:${encodeURIComponent(selection.model)}`;
  const effortControl = createEffortSelect({parent: el('agentComposer'), id: 'agentEffortSelect', t, onChange(value) {
    if (disposed || disabled) return;
    selection.effort = value; ++routeRevision; storageSet(effortKey(), value); notify(true);
  }});
  effortControl.element.id = 'agentEffortControl';
  const paintEffort = () => effortControl.update({catalog: effortCatalog, model: selection.model, value: selection.effort, disabled: disabled || !!current()?.unavailable, allowDefault: !!current()?.models && !current()?.unavailable});
  // Applies the model's remembered effort when its facts confirm it, and
  // resets it with a notice only when they are known and do not offer it.
  // Unknown facts are a wait, not a verdict: the route carries no effort
  // meanwhile, the remembered value stays stored, and pendingEffort settles
  // it once they arrive. A probe that failed or is still running erases nothing.
  function restoreInheritedEffort(catalog = effortCatalog) {
    selection.effort = storageGet(effortKey());
    if (!selection.effort) return;
    const capability = resolveConversationEffort(catalog, selection.model);
    if (!capability.known || capability.error) {
      selection.effort = '';
      pendingEffort = {provider: selection.provider, model: selection.model, ready: false};
      return;
    }
    if (capability.options.some(value => value.id === selection.effort)) return;
    const previous = selection.effort;
    selection.effort = ''; storageSet(effortKey(), '');
    onEffortAdjusted(t('agent.effort_reset_default').replace(/\{(effort|provider|model)\}/g, (_, key) =>
      ({effort: previous, provider: selection.provider, model: selection.model || t('agent.effort_default').toLocaleLowerCase()})[key]));
  }
  const effortPending = () => !!pendingEffort && pendingEffort.provider === selection.provider && pendingEffort.model === selection.model;
  // Settles a pending remembered effort against its model's facts: applied
  // when they confirm it, reset with the usual notice otherwise. While the
  // controller is disabled a send may be in flight with the route it
  // captured, so the route waits for setDisabled(false) and keeps the facts
  // that arrived meanwhile: a refresh of the same route during the send (a
  // provider snapshot, an expired catalog) empties effortCatalog while it
  // loads them again, and must not turn a confirmed effort into a reset.
  // Reports whether the route's effort changed; the caller publishes it.
  function settleEffort() {
    if (!effortPending()) { pendingEffort = null; return false; }
    const facts = resolveConversationEffort(effortCatalog, selection.model).known ? effortCatalog : pendingEffort.facts || effortCatalog;
    if (disabled) { pendingEffort.ready = true; pendingEffort.facts = facts; return false; }
    pendingEffort = null;
    const before = selection.effort;
    restoreInheritedEffort(facts);
    if (selection.effort === before) return false;
    ++routeRevision;
    return true;
  }
  const add = (node, event, handler) => {
    node?.addEventListener(event, handler);
    removers.push(() => node?.removeEventListener(event, handler));
  };
  const option = (value, text) => {
    const node = document.createElement('option'); node.value = value; node.textContent = text; return node;
  };
  function paintModels(catalog, loading = false) {
    if (!models) return;
    const available = conversationModelChoices(selection.provider, catalog, selection.model);
    // This is a choice, not a transient label for an empty saved value. Keep
    // native agents' no-override option available after + and history restore.
    const nativeRoute = selection.provider.startsWith('cli:');
    const defaultLabel = nativeRoute ? t('agent.schedule_inherit_model', 'default')
      : !available.length && loading ? t('agent.loading_models') : '';
    // A native CLI discovers its catalog slowly. Until any names arrive, say so
    // on the choice shown meanwhile, so the picker does not look like it holds
    // only the default; a refresh behind listed names changes nothing.
    const listed = (catalog?.models || []).some(model => typeof model === 'string' && model);
    const placeholderLabel = nativeRoute && loading && !listed ? `${defaultLabel} · ${t('agent.loading_models')}` : defaultLabel;
    const markup = JSON.stringify([selection.provider, placeholderLabel, available]);
    if (markup !== modelMarkup) {
      modelMarkup = markup; models.innerHTML = '';
      if (defaultLabel) {
        const placeholder = option('', placeholderLabel);
        placeholder.disabled = !selection.provider.startsWith('cli:');
        models.appendChild(placeholder);
      }
      for (const model of available) models.appendChild(option(model.value, model.label));
    }
    models.value = selection.model;
    models.classList.toggle('hidden', !current()?.models || !available.length && !defaultLabel);
    models.setAttribute('aria-busy', String(loading));
    modelPicker.sync();
  }
  function prefetch(entry) {
    if (disposed || !entry.models || entry.unavailable) return;
    const model = entry.id === selection.provider ? selection.model : storageGet(`agent-model:${entry.id}`) || entry.meta.model || '';
    // Hover/focus starts read-only discovery before the user selects a route.
    // Failures are reported only if that provider is actually selected.
    void catalogs.load(entry.id, model).catch(() => {});
  }
  function close() {
    if (list?.contains?.(document.activeElement)) display?.focus?.({ preventScroll: true });
    picker?.classList.remove('open'); list?.classList.add('hidden'); display?.setAttribute('aria-expanded', 'false');
  }
  // The provider in use stays in the list even when the user left it out.
  const hiddenInUse = () => current()?.hidden ? selection.provider : '';
  function sync() {
    if (disposed) return;
    if (hiddenInUse() !== listedHidden) { render(); return; }
    if (select) select.value = selection.provider;
    if (label) label.textContent = current()?.shortLabel || current()?.label ||
      (state && !state.scanning ? selection.provider || t('agent.no_providers') : loadFailed
        ? t('agent.providers_unavailable', 'Providers unavailable') : t('home.loading', 'Loading...'));
    list?.querySelectorAll('.agent-provider-list-row').forEach(row => row.setAttribute('aria-selected', String(row.dataset.id === selection.provider)));
    if (select) select.disabled = disabled || !state;
    if (display) display.disabled = disabled || !state;
    if (models) models.disabled = disabled || !!current()?.unavailable;
    modelPicker.sync();
    paintEffort();
    paintNative();
  }
  function render() {
    if (!select || !list || disposed) return;
    groups = conversationProviderGroups(state);
    // A saved session's missing provider is explicit, never replaced silently.
    // While agents and local servers are still being looked for it is pending.
    if (selection.provider && !entries().some(e => e.id === selection.provider)) {
      const pending = !!state?.scanning && /^(cli|local):/.test(selection.provider);
      groups.push({label: t('agent.providers_unavailable', 'Providers unavailable'), entries: [
        {id: selection.provider, label: pending ? t('home.loading', 'Loading...') : selection.provider,
          models: !selection.provider.startsWith('builtin:'), meta: {}, unavailable: true, pending},
      ]});
    }
    if (!selection.provider) selection.provider = entries().find(entry => !entry.hidden)?.id || '';
    listedHidden = hiddenInUse();
    const definitions = new Map(entries().filter(entry => entry.models).map(entry => [entry.id, JSON.stringify(entry.meta)]));
    for (const [id, value] of providerDefinitions) {
      if (definitions.get(id) === value) continue;
      catalogs.invalidate(id);
      // Facts a pending effort kept during a send described the old definition.
      if (pendingEffort?.provider === id) pendingEffort.facts = null;
    }
    providerDefinitions.clear(); for (const [id, value] of definitions) providerDefinitions.set(id, value);
    const listed = groups.map(group => ({label: group.label, entries: group.entries.filter(entry => !entry.pending && (!entry.hidden || entry.id === listedHidden))}));
    const markup = JSON.stringify(listed.map(group => [group.label, group.entries.map(entry => [entry.id, entry.label, entry.shortLabel, entry.unavailable])]));
    if (markup === providerMarkup) { sync(); return; }
    providerMarkup = markup;
    select.innerHTML = ''; list.innerHTML = '';
    for (const group of listed.filter(g => g.entries.length)) {
      const optgroup = document.createElement('optgroup'); optgroup.label = group.label;
      const heading = document.createElement('div'); heading.className = 'agent-provider-list-group'; heading.textContent = group.label;
      list.appendChild(heading);
      for (const entry of group.entries) {
        const nativeOption = option(entry.id, entry.shortLabel || entry.label); nativeOption.disabled = !!entry.unavailable;
        optgroup.appendChild(nativeOption);
        const row = document.createElement('button'); row.type = 'button';
        row.className = 'agent-provider-list-row'; row.disabled = !!entry.unavailable;
        row.setAttribute('role', 'menuitem'); row.dataset.id = entry.id; row.textContent = entry.label;
        row.setAttribute('aria-disabled', String(!!entry.unavailable));
        row.addEventListener('click', () => { if (!disposed && !disabled && !entry.unavailable) { close(); void choose({provider: entry.id, model: ''}); } });
        row.addEventListener('pointerenter', () => prefetch(entry));
        row.addEventListener('focus', () => prefetch(entry));
        list.appendChild(row);
      }
      select.appendChild(optgroup);
    }
    if (!listed.some(group => group.entries.length)) select.appendChild(option('', t('agent.no_providers')));
    sync();
  }
  function loadModels(provider, model = '') {
    return catalogs.load(provider, model);
  }
  async function refreshEffort(epoch) {
    if (!current()?.models || current()?.unavailable) { paintEffort(); return; }
    if (resolveConversationEffort(effortCatalog, selection.model).known) {
      if (effortPending() && settleEffort()) notify(true);
      paintEffort(); return;
    }
    const listed = effortPending();
    try {
      const response = await loadModels(selection.provider, selection.model);
      if (disposed || epoch !== revision) return;
      effortCatalog = response;
    } catch { if (!disposed && epoch === revision) effortCatalog = null; }
    if (disposed || epoch !== revision) return;
    if (listed) {
      // A model picked before its facts arrived: show the confirmed catalog,
      // or keep the list it was picked from when they failed, then settle its
      // remembered effort against the facts now known.
      const shown = effortCatalog || catalogs.peekNames(selection.provider) || catalogs.peek(selection.provider, selection.model);
      if (shown) paintModels(shown);
      if (settleEffort()) notify(true);
    }
    paintEffort();
  }
  async function choose(value, persist = true, preserveDefault = exactModel) {
    if (disposed) return getSelection();
    // Fence a real provider click before asynchronous model discovery. An
    // intent is not a complete route and must never persist an empty model.
    if (persist) onIntent();
    const rememberEffort = persist && !Object.prototype.hasOwnProperty.call(value, 'effort')
      || !!pendingModelChoice && pendingModelChoice === value.provider;
    exactModel = persist ? false : preserveDefault;
    const next = {provider: currentProviderID(value.provider), model: String(value.model || ''), effort: String(value.effort || '')};
    if (next.provider !== selection.provider || persist) inheritedModelCandidate = '';
    if (next.provider !== selection.provider) pendingModelChoice = '';
    if (next.provider !== selection.provider || next.model !== selection.model) pendingEffort = null;
    const changed = next.provider !== selection.provider || next.model !== selection.model || next.effort !== selection.effort;
    const epoch = ++revision;
    if (changed) ++routeRevision;
    if (next.provider !== selection.provider) autoLoad = null;
    selection = next; effortCatalog = null;
    const entry = current();
    if (persist && selection.provider) storageSet('agent-provider', selection.provider);
    if (entry?.pending) {
      // The route waits unchanged; an inherited model is still unchecked.
      if (!exactModel && !selection.provider.startsWith('cli:')) { inheritedModelCandidate ||= selection.model; selection.model = ''; }
      sync(); paintModels(null, true);
      return getSelection();
    }
    if (!entry?.models) {
      if (entry?.builtin) selection.model = '';
      sync();
      models?.classList.add('hidden');
      modelPicker.sync();
      notify(persist);
      if (entry?.builtin && visible) void refreshNative();
      else if (!shouldPollNative()) { clearTimeout(timer); timer = 0; }
      return getSelection();
    }
    models?.classList.remove('hidden');
    const rememberedModel = storageRead(`agent-model:${selection.provider}`);
    // Missing preference and an explicitly chosen native default are distinct.
    // Switching providers must not turn a saved no-override choice into the
    // first catalog entry. Existing initial selection without a choice stays.
    if (!selection.model && !exactModel && selection.provider.startsWith('cli:') && rememberedModel === '') exactModel = true;
    // Exact history must not borrow another chat's remembered model. Only a
    // native agent can resolve an empty model itself; API routes need an ID.
    const nativeDefault = selection.provider.startsWith('cli:');
    const inheritedModel = !nativeDefault && (!selection.model || !exactModel);
    if (inheritedModel && persist) pendingModelChoice = selection.provider;
    const preferred = selection.model || inheritedModelCandidate || (exactModel ? (nativeDefault ? '' : entry.meta.model || '') : rememberedModel || entry.meta.model || '');
    if (inheritedModel) inheritedModelCandidate = preferred;
    // Provider settings and remembered choices are candidates, not catalog
    // entries. Do not display, persist or send an unchecked inherited ID.
    selection.model = inheritedModel ? '' : preferred;
    const cached = entry.unavailable ? null : catalogs.peek(selection.provider, preferred);
    effortCatalog = cached;
    if (rememberEffort) restoreInheritedEffort();
    // Native names arrive seconds before effort facts: list them meanwhile.
    // Names already listed paint at once, so a focus refresh rebuilds nothing
    // (a replaced caption node loses the pending click in WebKit).
    const listing = !cached && !entry.unavailable && selection.provider.startsWith('cli:');
    sync(); paintModels(cached || (listing ? catalogs.peekNames(selection.provider) : null), !entry.unavailable);
    if (listing) {
      void catalogs.loadNames(selection.provider).then(names => {
        if (!disposed && epoch === revision && !effortCatalog) paintModels(names, true);
      }, () => {});
    }
    const notified = getSelection();
    if (!inheritedModel) {
      const userChoice = persist || pendingModelChoice === selection.provider;
      pendingModelChoice = '';
      notify(userChoice);
    }
    try {
      const response = entry.unavailable ? {models: []} : await loadModels(selection.provider, preferred);
      if (disposed || epoch !== revision) return getSelection();
      const available = [...new Set((response.models || []).filter(m => typeof m === 'string' && m))];
      if (!inheritedModel && preferred && !available.includes(preferred)) available.push(preferred);
      const initialModel = available.find(m => !/embed|bge|rerank/i.test(m)) || available[0] || '';
      selection.model = inheritedModel
        ? [preferred, entry.meta.model].find(model => model && available.includes(model)) || initialModel
        : preferred || (exactModel && nativeDefault || selection.provider === 'cli:claude' && initialModel === 'default' ? '' : initialModel);
      if (inheritedModel && selection.model) { exactModel = true; inheritedModelCandidate = ''; }
      effortCatalog = response;
      if (rememberEffort && selection.model !== notified.model) restoreInheritedEffort();
      paintModels(response);
      // An implicit provider default may differ from the first listed model.
      // Fetch that exact model's facts before advertising any effort choices.
      if ((response.effort || response.model_details?.length) && preferred !== selection.model) await refreshEffort(epoch);
    } catch (error) {
      if (disposed || epoch !== revision) return getSelection();
      // Keep the explicitly chosen model usable when discovery is unavailable.
      // Discovery can be unsupported by a custom API. Offer its configured
      // candidates for explicit selection, but never save an unchecked ID.
      // A native picker keeps the names it listed: only the facts failed.
      paintModels(cached || (listing ? catalogs.peekNames(selection.provider) : null) ||
        (inheritedModel ? {models: [preferred, entry.meta.model].filter(Boolean)} : null));
      report(`${entry.shortLabel || entry.label}: ${formatFriendlyError(error, t)}`);
    }
    if (disposed || epoch !== revision) return getSelection();
    // A refresh of the same route (focus, including the picker's own focus
    // after a pick, language or provider snapshots) can deliver the facts of a
    // model picked from the early names list instead of the pick's own request.
    const settled = effortPending() && settleEffort();
    paintEffort();
    // Focus/refresh may supersede discovery without replacing the user's
    // provider choice. Publish the final model once under that same intent.
    const userChoice = persist || pendingModelChoice === selection.provider || settled;
    pendingModelChoice = inheritedModel && !selection.model && userChoice ? selection.provider : '';
    if (inheritedModel || selection.provider !== notified.provider || selection.model !== notified.model || selection.effort !== notified.effort) notify(userChoice && !pendingModelChoice);
    return getSelection();
  }
  function reorderedSnapshot(snapshot, ids) {
    const providers = snapshot?.providers || [];
    if (ids.length !== providers.length) return null;
    const byID = new Map(providers.map(provider => [provider.id, provider]));
    return ids.every(id => byID.has(id)) ? {...snapshot, providers: ids.map(id => byID.get(id))} : null;
  }
  function readAgain(delay) {
    clearTimeout(readTimer);
    readTimer = setTimeout(() => { readTimer = 0; void refresh(undefined, true); }, delay);
  }
  // A native entry changes with its progress, which refreshNative follows.
  const entryState = () => { const entry = current(); return entry?.builtin ? entry.id : JSON.stringify(entry || null); };
  // again: the list asks by itself, for what the host has found meanwhile or
  // after a failure.
  async function refresh(snapshot, again = false) {
    if (disposed) return;
    if (snapshot?.provider_order_only) {
      // Presentation-only changes must not cancel model discovery, select a
      // different route, reset effort, or cause another model-list request.
      const ids = snapshot.provider_order;
      if (!Array.isArray(ids) || !ids.every(id => typeof id === 'string' && id) || new Set(ids).size !== ids.length) return;
      const ordered = state ? reorderedSnapshot(state, ids) : null;
      if (state && !ordered) return;
      latestProviderOrder = [...ids];
      ++providerOrderRevision;
      if (ordered) { state = ordered; render(); }
      return;
    }
    if (snapshot?.hidden_providers_only) {
      latestHidden = [...snapshot.hidden_providers];
      ++hiddenRevision;
      if (state) { state = {...state, hidden_providers: latestHidden}; render(); }
      return;
    }
    const orderEpoch = providerOrderRevision, hiddenEpoch = hiddenRevision;
    const epoch = ++refreshRevision;
    clearTimeout(readTimer); readTimer = 0;
    if (!again) { loadFailed = false; sync(); }
    if (snapshot !== undefined) {
      refreshRequest = null;
      // A saved route may now point at a different endpoint under the same ID.
      catalogs.invalidate();
    } else if (!refreshRequest) {
      const request = api('GET', '/api/v1/agent/providers').finally(() => { if (refreshRequest === request) refreshRequest = null; });
      refreshRequest = request;
    }
    try {
      const next = snapshot === undefined ? await refreshRequest : snapshot;
      if (disposed || epoch !== refreshRevision) return;
      const before = entryState();
      state = ((!state || orderEpoch !== providerOrderRevision) && latestProviderOrder
        ? reorderedSnapshot(next, latestProviderOrder) : null) || next;
      if (hiddenEpoch !== hiddenRevision) state = {...state, hidden_providers: latestHidden};
      loadFailed = false; readFailures = 0;
      render();
      if (state.scanning || state.checking) readAgain(1000);
      if (!again || entryState() !== before) await choose(selection, false);
    } catch (error) {
      if (disposed || epoch !== refreshRevision) return;
      loadFailed = true; sync();
      if (!again) report(formatFriendlyError(error, t));
      readAgain(Math.min(30_000, 1000 * 2 ** ++readFailures));
    }
  }
  function selectedVariant() { return state?.builtin?.variants?.find(v => v.id === current()?.variant); }
  function syncButtonMarquee() {
    marqueeFrame = 0;
    if (disposed || !button || !buttonViewport || !buttonTrack || !buttonLabel || button.classList.contains('hidden')) {
      if (button) button.classList.remove('is-marquee');
      marqueeActive = false; marqueeDistance = 0;
      return;
    }
    const viewportWidth = Number(buttonViewport.clientWidth) || 0;
    const labelRectWidth = buttonLabel.getBoundingClientRect ? buttonLabel.getBoundingClientRect().width : 0;
    const textWidth = Math.ceil(labelRectWidth || Number(buttonLabel.scrollWidth) || 0);
    if (viewportWidth <= 0 || textWidth <= 0) return;
    // Match the 8 px resting inset (2 px button padding + 6 px fade-free zone on each side).
    const safeWidth = Math.max(0, viewportWidth - 12);
    if (textWidth > safeWidth + 0.5) {
      const distance = Math.ceil(textWidth + 28);
      if (!marqueeActive || Math.abs(distance - marqueeDistance) > 4) {
        marqueeDistance = distance;
        button.style.setProperty('--marquee-distance', `${distance}px`);
        button.style.setProperty('--marquee-duration', `${Math.max(4.5, +(distance / 36).toFixed(2))}s`);
      }
      button.classList.add('is-marquee');
      marqueeActive = true;
    } else {
      button.classList.remove('is-marquee');
      marqueeActive = false;
      marqueeDistance = 0;
    }
  }
  function scheduleMarqueeSync() {
    if (disposed || !buttonViewport || !buttonLabel) return;
    if (typeof requestAnimationFrame === 'function') {
      if (!marqueeFrame) marqueeFrame = requestAnimationFrame(syncButtonMarquee);
    } else {
      syncButtonMarquee();
    }
  }
  function setButtonText(nextText) {
    if (buttonLabel) {
      if (nextText !== lastButtonText) {
        lastButtonText = nextText;
        buttonLabel.textContent = nextText;
        buttonTrack?.setAttribute('data-marquee-text', nextText);
      }
      scheduleMarqueeSync();
      return;
    }
    button.textContent = nextText;
  }
  function activeStopKind(view) {
    if (view.action === 'stop' && view.stopKind) return view.stopKind;
    if (!command && waiting && ['engine', 'download', 'load'].includes(waiting.kind)) {
      return waiting.kind === 'download' && !selectedVariant()?.downloaded ? 'download' : 'engine';
    }
    return '';
  }
  function paintNative() {
    if (!button || disposed) return;
    const entry = current();
    const variant = selectedVariant(), cached = !!variant && (variant.downloaded || ['downloaded','loaded'].includes(variant.state));
    const view = conversationBuiltinView(state?.builtin, entry?.variant);
    if (deleteButton) {
      deleteButton.classList.toggle('hidden', !entry?.builtin || !cached || state?.builtin?.transport === 'absent');
      deleteButton.disabled = disabled || confirmingAction || !!command || !!waiting || !!queuedLoad || view.busy || view.disabled;
      deleteButton.title = t('agent.delete_model'); deleteButton.setAttribute('aria-label',deleteButton.title);
    }
    button.classList.toggle('hidden', !entry?.builtin);
    if (!entry?.builtin) {
      button.classList.remove('is-marquee');
      marqueeActive = false; marqueeDistance = 0;
      return;
    }
    const rawError = nativeCommandErrors.get(entry.variant || '') || view.error || nativeReadError;
    const friendlyError = rawError ? (formatBuiltinFailure(variant, rawError, t) || formatFriendlyError(rawError, t)) : '';
    const pending = command || waiting;
    const stoppableWait = !command && !!waiting && ['engine', 'download', 'load'].includes(waiting.kind);
    const stopKind = activeStopKind(view);
    button.disabled = disabled || confirmingAction || !!command || (!!waiting && !stoppableWait) || (!stopKind && view.disabled);
    button.dataset.state = pending ? 'loading' : view.state;
    button.style.setProperty('--dl', `${view.progress}%`);
    button.title = friendlyError || view.title || (stopKind ? t(stopKind === 'download' ? 'agent.stop_download_hint' : 'agent.stop_engine_hint') : '');
    const showPendingLabel = !!pending && (pending.kind === 'stop' || pending.kind === 'delete' || pending.kind === 'unload' || view.state !== 'loading');
    const labelText = showPendingLabel
      ? t(pending.kind === 'delete' ? 'agent.deleting_model' : pending.kind === 'stop' ? 'agent.stopping_engine' : pending.kind === 'engine' ? 'agent.initializing' : pending.kind === 'unload' ? 'agent.unloading' : 'agent.builtin_loading') : view.text;
    setButtonText(labelText);
  }
  function reconcileNative(status) {
    const variant = status.variants?.find(v => v.id === waiting?.variant);
    if (waiting && (status.error || (waiting.kind !== 'engine' && waiting.kind !== 'stop' && variant?.error) || (waiting.kind === 'engine' && status.alive)
      || waiting.kind === 'stop'
      || (waiting.kind === 'unload' && !variant?.unloading && variant?.state !== 'loaded')
      || ((waiting.kind === 'download' || waiting.kind === 'load') && ['downloading', 'loading', 'loaded', 'error'].includes(variant?.state || status.state)))) waiting = null;
    for (const item of status.variants || []) {
      if (item.recovery?.outcome !== 'failed') continue;
      const key = `${item.id}:${item.recovery.revision}`;
      if (reported.has(key)) continue;
      reported.add(key);
      if (reported.size > 64) reported.delete(reported.values().next().value);
      const raw = item.error || item.recovery.error || t('agent.builtin_retry');
      if (item.id === current()?.variant) lastNativeStatusError = `${item.id}:${raw}`;
      report(formatBuiltinFailure(item, raw, t) || formatFriendlyError(raw, t));
    }
    const entry = current();
    if (entry?.builtin && !((waiting?.kind === 'engine' || waiting?.kind === 'stop') && !status.alive && !status.error)) {
      const view = conversationBuiltinView(status, entry.variant);
      if (view.error) {
        const key = `${entry.variant || ''}:${view.error}`;
        if (key !== lastNativeStatusError) {
          lastNativeStatusError = key;
          const activeVariant = status.variants?.find(v => v.id === entry.variant);
          report(formatBuiltinFailure(activeVariant, view.error, t) || formatFriendlyError(view.error, t));
        }
      } else {
        lastNativeStatusError = '';
      }
    }
  }
  async function refreshNative(force = false) {
    clearTimeout(timer); timer = 0;
    if (disposed || (!force && !shouldPollNative())) return;
    if (nativeRequest) return nativeRequest;
    nativeRequest = (async () => {
      const epoch = nativeRevision;
      try {
        const status = await api('GET', '/api/v1/agent/builtin');
        if (disposed || command || epoch !== nativeRevision) return;
        nativeReadError = ''; lastNativeReadError = '';
        state.builtin = status; reconcileNative(status);
        for (const item of status.variants || []) if (status.alive && item.state === 'loaded' && !item.error) nativeCommandErrors.delete(item.id);
        paintNative(); onBuiltinStatus({provider: current()?.id || '', variant: current()?.variant || '', status});
        const variant = selectedVariant();
        // The start-engine intent waits out every boot cache probe (they run
        // one variant after another) and any other hold that disables the
        // button; it is consumed only once the load could actually be sent.
        // It never evicts a model something else made resident meanwhile.
        if (autoLoad && autoLoad === current()?.variant && status.alive && variant && !conversationBuiltinView(status, variant.id).busy && !conversationBuiltinView(status, variant.id).disabled) {
          autoLoad = null;
          const resident = (status.variants || []).some(v => v !== variant && (v.active || v.state === 'loaded'));
          if (variant.state === 'downloaded' && !resident && !command && !waiting) void nativeCommand('load');
        }
      } catch (error) {
        // A failed poll leaves the last observed native state intact. Surface
        // each distinct read error once as a toast instead of spamming every 1.5 s.
        if (!disposed && !command && epoch === nativeRevision) {
          nativeReadError = error.message || String(error);
          paintNative();
          if (nativeReadError !== lastNativeReadError) {
            lastNativeReadError = nativeReadError;
            report(formatFriendlyError(error, t));
          }
        }
      }
      finally {
        nativeRequest = null;
        if (shouldPollNative()) {
          const v = conversationBuiltinView(state?.builtin, current()?.variant);
          timer = setTimeout(refreshNative, builtinWatch || command || waiting || v.busy || v.disabled ? 1500 : 5000);
        }
      }
    })();
    return nativeRequest;
  }
  function refreshBuiltin() {
    // prepareBuiltin starts a status poll before its promise reaches the
    // panel. If that poll wins the microtask race, take one fresh observation
    // after the queue has marked itself prepared instead of waiting for the
    // ordinary timer.
    const inFlight = nativeRequest;
    const refreshed = refreshNative(builtinWatch);
    return inFlight ? refreshed.then(() => refreshNative(builtinWatch)) : refreshed;
  }
  async function nativeCommand(kind, {stopKind = ''} = {}) {
    if (disposed || disabled || confirmingAction || command || !current()?.builtin) return;
    if (waiting && kind !== 'stop') return;
    const entry = current(), view = conversationBuiltinView(state?.builtin, entry.variant);
    if (kind !== 'stop' && view.disabled) return;
    if (kind === 'absent') { report(t('agent.builtin_absent_note')); return; }
    let requestKind = kind;
    if (kind === 'stop') {
      const effectiveStopKind = stopKind || activeStopKind(view);
      if (!effectiveStopKind) return;
      const route = routeRevision;
      confirmingAction = true; paintNative();
      let confirmed = false;
      try {
        const isDownload = effectiveStopKind === 'download';
        confirmed = await confirmDialog({
          title: t(isDownload ? 'agent.stop_download_title' : 'agent.stop_engine_title'),
          message: t(isDownload ? 'agent.stop_download_confirm' : 'agent.stop_engine_confirm'),
          confirmLabel: t('agent.stop_action'), cancelLabel: t('modal.cancel'),
          destructive: true, icon: 'stop', opener: button, wholePixels: true,
        });
      } finally { confirmingAction = false; paintNative(); }
      const latest = current(), latestView = conversationBuiltinView(state?.builtin, latest?.variant);
      if (!confirmed || disposed || disabled || command || queuedLoad || route !== routeRevision
        || latest?.id !== entry.id || !activeStopKind(latestView)) return;
      autoLoad = null; waiting = null;
    } else if (kind === 'unload') {
      const route = routeRevision;
      let stopEngine = false;
      confirmingAction = true; paintNative();
      let confirmed = false;
      try {
        confirmed = await confirmDialog({title: t('agent.unload'), message: t('agent.unload_confirm'),
          confirmLabel: t('agent.unload'), cancelLabel: t('modal.cancel'), destructive: false, icon: 'unload', opener: button, wholePixels: true,
          checkbox: {
            label: tr => tr('agent.unload_stop_engine', 'Also stop the built-in engine'),
            onChange: checked => { stopEngine = checked; },
          }});
      } finally { confirmingAction = false; paintNative(); }
      // Polls and route changes continue while the modal is open. Approval
      // belongs only to this still-loaded model and the original route.
      const latest = current(), latestView = conversationBuiltinView(state?.builtin, latest?.variant);
      if (!confirmed || disposed || disabled || command || waiting || queuedLoad || route !== routeRevision
        || latest?.id !== entry.id || latest?.variant !== entry.variant || latestView.disabled || latestView.action !== 'unload') return;
      if (stopEngine) { requestKind = 'stop'; autoLoad = null; }
    }
    const epoch = revision;
    const intent = {kind: requestKind, variant: entry.variant};
    ++nativeRevision; command = intent; nativeCommandErrors.delete(entry.variant || ''); lastNativeStatusError = ''; lastNativeReadError = ''; paintNative();
    try {
      await api('POST', `/api/v1/agent/builtin/${requestKind}`, (requestKind === 'download' || requestKind === 'load') && entry.variant ? {variant: entry.variant} : {}, 0);
      waiting = intent;
      if (requestKind === 'engine' && !disposed && epoch === revision && selection.provider === entry.id) autoLoad = entry.variant || null;
      if (requestKind === 'stop') autoLoad = null;
    } catch (error) { autoLoad = null; nativeCommandErrors.set(entry.variant || '', error.message || String(error)); report(formatBuiltinFailure(selectedVariant(), error, t) || formatFriendlyError(error, t)); }
    finally { command = null; paintNative(); void refreshNative(); }
  }
  async function deleteModel() {
    const entry = current(), variant = selectedVariant();
    if (!entry?.builtin || !variant || deleteButton?.disabled || deleteButton?.classList.contains('hidden')) return;
    if (!confirm(t('agent.delete_model_confirm').replace('{model}',entry.shortLabel || entry.label))) return;
    autoLoad = null; ++nativeRevision; command = {kind:'delete',variant:variant.id}; paintNative();
    try {
      await api('DELETE','/api/v1/agent/builtin/cache',{variant:variant.id},0);
      // Invalidate the proven cached fact only after the engine acknowledges.
      const saved = state?.builtin?.variants?.find(v=>v.id===variant.id);
      if (saved) Object.assign(saved,{downloaded:false,state:'idle',active:false,progress:0});
    } catch (error) { report(error?.code === 'builtin_generating' ? t('agent.delete_model_generating') : formatFriendlyError(error, t)); }
    finally { command = null; paintNative(); void refreshNative(); }
  }
  async function prepareBuiltin(route, {isCancelled} = {}) {
    const providerID = currentProviderID(route?.provider);
    if (disposed || !providerID.startsWith('builtin:')) return {cancelled: true};
    if (providerID !== selection.provider || String(route.model || '') !== selection.model) return {cancelled: true};
    const entry = entries().find(item => item.id === providerID), variant = entry?.variant;
    // A saved route to a build the host no longer offers (the retired
    // builtin:q2) is refused visibly; the caller restores the draft and
    // shows this message instead of silently bouncing the send.
    if (entry?.unavailable) throw new Error(t('agent.select_provider'));
    if (!entry?.builtin || !variant) return {cancelled: true};
    // Once admitted from the user's send, model preparation belongs to that
    // session's queued message and survives panel collapse, chat switches and
    // picker changes; only explicit cancellation or disposal stops it.
    const owns = () => !disposed && !isCancelled?.();
    while (queuedLoad) {
      try { await queuedLoad; } catch (_) {}
      if (!owns()) return {cancelled: true};
    }
    const task = (async () => {
      await refreshNative(true);
      if (!owns()) return {cancelled: true};
      if (state?.builtin?.transport === 'absent') throw new Error(t('agent.builtin_absent_note'));
      if (!state?.builtin?.alive) {
        await api('POST', '/api/v1/agent/builtin/engine', {}, 0);
        if (!owns()) return {cancelled: true};
      }
      const accepted = await api('POST', '/api/v1/agent/builtin/load', {variant}, 0);
      if (!owns()) return {cancelled: true};
      if (!['loaded', 'accepted', 'pending'].includes(accepted?.status) || accepted.transport !== 'hosted' || accepted.variant !== variant) throw new Error(t('agent.builtin_retry'));
      void refreshNative(true);
      return accepted;
    })();
    queuedLoad = task;
    try { return await task; }
    finally { if (queuedLoad === task) queuedLoad = null; }
  }
  add(select, 'change', () => {
    if (disabled) return;
    const entry = entries().find(entry => entry.id === select.value);
    if (!entry || entry.unavailable) { sync(); return; }
    void choose({provider: select.value, model: ''});
  });
  add(models, 'change', () => {
    if (disabled || current()?.unavailable) return;
    const previousCatalog = effortCatalog;
    const epoch = ++revision; ++routeRevision; selection.model = models.value; exactModel = true; pendingModelChoice = ''; inheritedModelCandidate = '';
    effortCatalog = catalogs.peek(selection.provider, selection.model);
    // Picked from the early names list while the facts still load: keep that
    // list, and settle the model's remembered effort once its facts arrive
    // instead of erasing it now. The route never carries it unverified.
    const listed = !effortCatalog && !previousCatalog && selection.provider.startsWith('cli:') ? catalogs.peekNames(selection.provider) : null;
    pendingEffort = listed ? {provider: selection.provider, model: selection.model, ready: false} : null;
    if (listed) selection.effort = ''; else restoreInheritedEffort();
    paintModels(effortCatalog || previousCatalog || listed, !!listed);
    storageSet(`agent-model:${selection.provider}`, selection.model); paintEffort(); notify(true); void refreshEffort(epoch);
  });
  add(models, 'focus', () => { if (!disabled && current()?.models && !current()?.unavailable) void choose(selection, false); });
  add(effortControl.select, 'focus', () => {
    if (disabled || !current()?.models || current()?.unavailable) return;
    effortCatalog = catalogs.peek(selection.provider, selection.model); paintEffort(); void refreshEffort(revision);
  });
  add(display, 'click', () => {
    if (disabled) return;
    if (picker.classList.contains('open')) close();
    else { picker.classList.add('open'); list.classList.remove('hidden'); display.setAttribute('aria-expanded', 'true'); }
  });
  add(document, 'click', event => { if (picker && !picker.contains(event.target)) close(); });
  add(document, 'keydown', event => { if (event.key === 'Escape') close(); });
  add(document, 'mdx:lang-changed', () => { effortControl.refreshLabels(); if (state) { render(); void choose(selection, false); } else sync(); });
  add(button, 'click', () => {
    if (button.disabled) return;
    const view = conversationBuiltinView(state?.builtin, current()?.variant);
    const stopKind = activeStopKind(view);
    if (stopKind) { void nativeCommand('stop', {stopKind}); return; }
    void nativeCommand(view.action);
  });
  add(deleteButton,'click',()=>{ void deleteModel(); });
  if (buttonViewport && typeof ResizeObserver === 'function') {
    const marqueeObserver = new ResizeObserver(() => scheduleMarqueeSync());
    marqueeObserver.observe(buttonViewport);
    removers.push(() => marqueeObserver.disconnect());
  }
  if (buttonViewport && document.fonts?.ready?.then) {
    document.fonts.ready.then(() => { if (!disposed) scheduleMarqueeSync(); }, () => {});
  }
  sync();
  return {
    refresh, getSelection, prepareBuiltin, refreshBuiltin,
    hasPendingChoice() { return !!pendingModelChoice; },
    async setSelection(value, {modelOrigin = 'explicit'} = {}) {
      if (disposed) return getSelection();
      // An applied route is authoritative, including its effort. Applying the
      // very model a remembered effort waits for, with no effort, changes
      // nothing, so the wait goes on: a new chat adopting the composer's route,
      // then re-applying it as its running turn. A switch decides ownership.
      const echo = !!pendingEffort && pendingEffort.provider === currentProviderID(value?.provider) &&
        pendingEffort.model === String(value?.model || '') && !value?.effort;
      pendingModelChoice = ''; if (!echo) pendingEffort = null;
      exactModel = (modelOrigin !== 'inherited' || String(value?.provider || '').startsWith('cli:')) && Object.prototype.hasOwnProperty.call(value || {}, 'model');
      inheritedModelCandidate = exactModel ? '' : String(value?.model || '');
      const next = {provider: currentProviderID(value?.provider), model: String(value?.model || ''), effort: String(value?.effort || '')};
      if (next.provider !== selection.provider || next.model !== selection.model || next.effort !== selection.effort) {
        if (next.provider !== selection.provider) autoLoad = null;
        ++routeRevision;
      }
      selection = next; ++revision;
      if (!state) { await refresh(); return getSelection(); } render(); return choose(selection, false);
    },
    // A pending remembered effort belongs to the conversation where it was
    // picked, so a switch ends it, except into the chat created from that
    // same new-chat composer (by its send), which the panel keeps it for.
    invalidateDiscovery({keepPendingEffort = false} = {}) {
      ++revision; ++routeRevision; pendingModelChoice = ''; inheritedModelCandidate = '';
      if (!keepPendingEffort) pendingEffort = null;
    },
    setDisabled(value) {
      if (disabled === !!value) return;
      disabled = !!value; if (disabled) close();
      // Facts that arrived while a send held the route settle now.
      if (!disabled && pendingEffort?.ready && settleEffort()) notify(true);
      sync();
    },
    setVisible(value) {
      visible = !!value;
      if (!visible) { close(); modelPicker.close(); effortControl.close(); }
      if (!shouldPollNative()) { clearTimeout(timer); timer = 0; }
      if (visible) { scheduleMarqueeSync(); if (current()?.builtin) void refreshNative(); }
    },
    setBuiltinWatch(value) {
      const next = !!value;
      if (builtinWatch === next) return;
      builtinWatch = next;
      if (builtinWatch) {
        if (!disposed && !nativeRequest) { clearTimeout(timer); timer = setTimeout(refreshNative, 1500); }
      } else if (!shouldPollNative()) {
        clearTimeout(timer); timer = 0;
      }
    },
    dispose() { disposed = true; ++revision; catalogs.invalidate(); clearTimeout(timer); clearTimeout(readTimer); if (marqueeFrame && typeof cancelAnimationFrame === 'function') { cancelAnimationFrame(marqueeFrame); marqueeFrame = 0; } removers.forEach(remove => remove()); effortControl.dispose(); modelPicker.dispose(); close(); },
  };
}
