import {api, createRequestID, listen} from '../api.js';
import {t, translationRevision} from '../i18n.js';
import {esc} from '../util.js';
import {showSection} from '../router.js';
import {confirmDialog} from './confirm-dialog.js';
import {startDevelopmentConversation} from './conversation-panel.js';
import {developmentTarget} from './development-targets.js';
import {installStackProvider} from './apps.js';

const endpoint = '/api/v1/development/stacks';
const pending = new Map(), uncertain = new Map();
let catalog = null, generation = 0, timer = null, initialized = false, disposed = false, loadError = '', actionError = '', lookupCursor = 0, renderFingerprint = '';
const text = (key, fallback) => t(`development.${key}`, fallback);
const label = (key, fallback) => esc(text(key, fallback));
const host = () => document.getElementById('developmentEnvironments');
const action = (owner, name) => owner?.allowed_actions?.find(item => item.name === name);
const permitted = (owner, name) => action(owner, name)?.allowed === true;
const profileBases = providerID => (catalog?.environments || []).filter(environment => environment.provider_id === providerID && environment.source !== 'composite' && permitted(environment, 'prepare_profile'));
const prepareOwner = provider => {
  const base = profileBases(provider?.id)[0];
  return permitted(provider, 'prepare') || !base ? provider : {allowed_actions: [{...action(base, 'prepare_profile'), name: 'prepare'}]};
};
const keyFor = (name, id = '') => `${name}:${id}`;
const blocked = key => pending.has(key) || uncertain.has(key);
const active = operation => ['queued', 'running', 'cancelling'].includes(operation.state);
const visibleOperation = operation => active(operation) || Boolean(operation.error?.message) || operation.side_effect === 'unknown';
const isNoRuntime = (provider, envs) => action(provider, 'prepare')?.reason_code === 'not_required' && !permitted(provider, 'attach') && !envs.length;
const canConfigure = provider => permitted(prepareOwner(provider), 'prepare') || permitted(provider, 'attach');
const profileVariantText = (provider, profile) => {
  if (typeof profile?.variant === 'string' && profile.variant.trim()) return profile.variant.trim();
  const name = String(profile?.name || '').trim();
  const pName = String(provider?.name || '').trim();
  if (pName && name.startsWith(pName)) {
    const trimmed = name.slice(pName.length).replace(/^[\s·\-—:/]+/, '').trim();
    if (trimmed) return trimmed;
  }
  return name || profile?.id || '';
};
const profileReadyInEnvs = (profile, envs) => {
  const readyEnvs = envs.filter(e => e.status === 'ready' && !e.runtime_only);
  if (!readyEnvs.length) return false;
  if (profile.id === 'multidex.php/composer-http') return readyEnvs.some(e => e.tooling?.profile_id === profile.id || Boolean(e.tools?.composer_phar?.sha256) || e.source === 'composite');
  if (profile.id === 'multidex.jvm/maven-http') return readyEnvs.some(e => e.tooling?.profile_id === profile.id || Boolean(e.tools?.maven_launcher?.sha256));
  if (profile.id === 'multidex.jvm/gradle-http') return readyEnvs.some(e => e.tooling?.profile_id === profile.id || Boolean(e.tools?.gradle_launcher?.sha256));
  if (profile.id === 'multidex.dotnet/framework-dependent-http') return readyEnvs.some(e => Object.entries(e.tools || {}).some(([k, v]) => k.startsWith('framework/dotnet/') && Boolean(v?.sha256)));
  return true;
};
const phase = value => text(`phase_${value}`, value || text('pending', 'Pending'));
const button = (name, id, title, owner, actionName = name, extraClass = '') => {
  const key = keyFor(name, id), rule = action(owner, actionName);
  const disabled = !rule?.allowed || blocked(key), busy = pending.has(key);
  return `<button type="button" class="btn btn--sm${extraClass ? ` ${extraClass}` : ''}${busy ? ' is-pending' : ''}" data-dev-action="${esc(name)}" data-dev-id="${esc(id)}" ${disabled ? 'disabled' : ''} title="${esc(rule?.message || title)}">${busy ? '<span class="btn-spinner" aria-hidden="true"></span>' : ''}<span class="development-btn-text">${esc(title)}</span></button>`;
};

function persistRequests() {
  try { sessionStorage.setItem('mdx-development-requests', JSON.stringify([...new Map([...uncertain, ...pending])].map(([key, value]) => ({key, request_id: value.request_id, ...(value.operation_id ? {operation_id: value.operation_id} : {})})))); } catch {}
}

export function initDevelopmentEnvironments() {
  if (initialized || !host()) return;
  initialized = true;
  try {
    const saved = JSON.parse(sessionStorage.getItem('mdx-development-requests') || '[]');
    if (Array.isArray(saved)) for (const item of saved.slice(0, 100)) if (typeof item.key === 'string' && typeof item.request_id === 'string') uncertain.set(item.key, {request_id: item.request_id, ...(typeof item.operation_id === 'string' ? {operation_id: item.operation_id} : {})});
  } catch {}
  host().addEventListener('click', event => {
    const control = event.target.closest('[data-dev-action]');
    if (control && !control.disabled) void handleAction(control.dataset.devAction, control.dataset.devId, control);
  });
  document.addEventListener('mdx:lang-changed', render);
  document.addEventListener('mdx:open-development-environments', openDevelopmentEnvironments);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) schedule(); });
  listen('module_installed', () => { if (visible()) void loadDevelopmentEnvironments(); });
  window.addEventListener('pagehide', () => { disposed = true; generation++; clearTimeout(timer); }, {once: true});
  render();
}

export function openDevelopmentEnvironments() {
  showSection('settings');
  void loadDevelopmentEnvironments();
  host()?.scrollIntoView({block: 'start'});
  host()?.focus({preventScroll: true});
}

export function developmentEnvironmentSummary() {
  return catalog ? text('ready_count', 'Ready environments: {count}').replace('{count}', String(catalog.environments.filter(environment => environment.status === 'ready').length)) : text('not_scanned', 'Not scanned yet');
}

function visible() { return !disposed && !document.hidden && host()?.closest('.content-section')?.classList.contains('active'); }
function schedule() {
  clearTimeout(timer);
  if (visible()) timer = setTimeout(() => void loadDevelopmentEnvironments(), catalog?.operations?.some(active) || uncertain.size ? 1500 : 5000);
}

export async function loadDevelopmentEnvironments() {
  if (!host() || disposed) return;
  initDevelopmentEnvironments();
  const request = ++generation;
  try {
    const next = await api('GET', endpoint);
    if (disposed || request !== generation) return;
    if (next?.schema !== 'mdx-stacks/1' || !Array.isArray(next.providers) || !Array.isArray(next.environments) || !Array.isArray(next.operations)) throw new Error(text('unavailable', 'Development environments are unavailable'));
    if (catalog && next.revision < catalog.revision) throw new Error(text('stale_revision', 'The host returned an older environment revision. Refresh after recovery.'));
    catalog = next; loadError = '';
    const hadUncertain = uncertain.size > 0;
    let missingRequest = false;
    for (const [key, item] of uncertain) if (catalog.operations.some(operation => operation.request_id === item.request_id && (item.operation_id ? operation.id === item.operation_id : operation.origin === 'settings'))) uncertain.delete(key);
    const missing = [...uncertain];
    if (missing.length) {
      const batch = [...missing, ...missing].slice(lookupCursor % missing.length, lookupCursor % missing.length + Math.min(4, missing.length));
      lookupCursor += batch.length;
      const recovered = await Promise.allSettled(batch.map(([, item]) => api('GET', item.operation_id ? `${endpoint}/operations/${encodeURIComponent(item.operation_id)}` : `${endpoint}/operations?request_id=${encodeURIComponent(item.request_id)}`)));
      if (disposed || request !== generation) return;
      recovered.forEach((result, index) => {
        const [key, item] = batch[index], operation = result.status === 'fulfilled' && result.value;
        // A lookup by request_id may race the original write. Only a missing
        // operation with an already assigned id settles a cancellation.
        if (item.operation_id && result.status === 'rejected' && result.reason?.status === 404 && uncertain.get(key) === item) {
          uncertain.delete(key);
          missingRequest = true;
          actionError ||= result.reason.message || text('unavailable', 'Development environments are unavailable');
          return;
        }
        if (operation?.id && operation.request_id === item.request_id && (item.operation_id ? operation.id === item.operation_id : !operation.origin || operation.origin === 'settings')) {
          catalog.operations = [...catalog.operations.filter(existing => existing.id !== operation.id), operation];
          uncertain.delete(key);
        }
      });
    }
    if (hadUncertain && !missingRequest && !uncertain.size) actionError = '';
    persistRequests(); render();
  } catch (error) {
    if (disposed || request !== generation) return;
    loadError = error.message; render();
  } finally { if (request === generation) schedule(); }
}

function render() {
  const root = host(); if (!root || disposed) return;
  const fingerprint = JSON.stringify([catalog, loadError, actionError, [...pending], [...uncertain], translationRevision()]);
  if (fingerprint === renderFingerprint) return;
  renderFingerprint = fingerprint;
  const focus = root.contains(document.activeElement) ? {...document.activeElement.dataset} : null;
  const focusedDetails = root.contains(document.activeElement) && document.activeElement.tagName === 'SUMMARY' ? document.activeElement.parentElement.dataset.devDetails : '';
  const opened = new Set([...root.querySelectorAll('details[open]')].map(node => node.dataset.devDetails));
  const readyCount = catalog ? catalog.environments.filter(environment => environment.status === 'ready').length : 0;
  const summaryParts = [];
  if (catalog && readyCount > 0) summaryParts.push(developmentEnvironmentSummary());
  if (catalog?.host_target) summaryParts.push(catalog.host_target);
  const summaryMeta = summaryParts.length ? `<span class="development-summary-meta" title="${label('host', 'Multidex host')}: ${esc(catalog?.host_target || '')}">${esc(summaryParts.join(' · '))}</span>` : '';
  const header = `<div class="development-section-head"><div class="development-section-title-row"><h3 id="developmentEnvironmentsTitle">${label('title', 'Development environments')}</h3>${summaryMeta}</div><div class="development-actions">${button('probe', '', text('detect', 'Detect'), catalog, 'probe', 'btn--ghost')}<button type="button" class="btn btn--sm" data-dev-action="add" ${catalog ? '' : 'disabled'}><span class="development-btn-text">${label('add', 'Add stack')}</span></button></div></div>`;
  const error = [loadError, actionError].filter(Boolean).map(message => `<p class="development-error" role="status">${esc(message)}</p>`).join('');
  const unknown = [...uncertain].map(([, item]) => `<p class="development-error" role="status">${label('unknown_outcome', 'Outcome unknown. Refresh to check the original request.')} <code>${esc(item.request_id)}</code></p>`).join('');
  if (!catalog) { root.innerHTML = header + error + (loadError ? '' : `<p role="status"><span class="btn-spinner" aria-hidden="true"></span> ${label('loading', 'Loading environments…')}</p>`) + unknown; return; }
  const providerChips = catalog.providers.map(provider => {
    const envs = catalog.environments.filter(environment => environment.provider_id === provider.id);
    const noRuntimeNeeded = isNoRuntime(provider, envs);
    if (!noRuntimeNeeded && !envs.length) return '';
    const profiles = Array.isArray(provider.profiles) ? provider.profiles : [];
    const prepareRule = action(provider, 'prepare');
    const isReady = noRuntimeNeeded || envs.some(environment => environment.status === 'ready');
    const primaryEnv = envs.find(environment => environment.id === catalog.preferences?.defaults?.[provider.id]) || envs.find(environment => environment.status === 'ready') || envs[0];
    const versionBadge = primaryEnv ? `<span class="development-chip-ver">${esc(primaryEnv.version || '—')}${envs.length > 1 ? ` +${envs.length - 1}` : ''}</span>` : '';
    const capabilities = profiles.map(profile => `<dt>${esc(profiles.length > 1 ? profileVariantText(provider, profile) : (profile.name || profile.id))}</dt><dd>${(profile.capabilities || []).map(capability => `${esc(developmentTarget(capability.target, text).label)}<br>${label('build_available', 'Build')}: ${esc(text(`build_${capability.build}`, capability.build || '—'))} · ${label('run_available', 'Run on this host')}: ${label(capability.run ? 'yes' : 'no', capability.run ? 'Yes' : 'No')}${capability.message ? ` — ${esc(capability.message)}` : ''}`).join('<br>')}</dd>`).join('');
    const variantsRow = profiles.length > 1 && !noRuntimeNeeded
      ? `<div class="development-chip-variants"><span class="development-chip-variants-label">${label('implementation', 'Implementation')}:</span>${profiles.map(profile => {
          const ready = profileReadyInEnvs(profile, envs);
          return `<span class="development-variant-badge ${ready ? 'is-ready' : 'is-missing'}" data-variant-profile="${esc(profile.id)}"><span class="development-dot${ready ? ' development-dot--ready' : ''}" aria-hidden="true"></span><span class="development-variant-badge-text">${esc(profileVariantText(provider, profile))}</span></span>`;
        }).join('')}</div>`
      : '';
    const environments = envs.map(environment => {
      const isDefault = catalog.preferences?.defaults?.[provider.id] === environment.id;
      const uses = Array.isArray(environment.used_by) ? environment.used_by : [];
      const sourceKey = environment.source === 'composite' ? 'composite' : environment.source === 'managed' ? 'managed' : 'system';
      return `<li class="development-environment" data-environment="${esc(environment.id)}"><div class="development-env-row"><div class="development-env-info"><strong class="development-env-version">${esc(environment.version || '—')}</strong> <span class="development-state development-state--${['ready', 'unavailable', 'invalid'].includes(environment.status) ? environment.status : 'unavailable'}">${esc(phase(environment.status))}</span> <span class="development-env-meta">· ${label(sourceKey, sourceKey === 'composite' ? 'Runtime + Multidex tools' : sourceKey === 'managed' ? 'Multidex' : 'System')}${isDefault ? ` · ${label('default', 'Default')}` : ''}</span></div>
        <div class="development-actions">${button('set_default', environment.id, isDefault ? text('default', 'Default') : text('use_default', 'Use by default'), isDefault ? null : environment, 'set_default', 'btn--ghost')}${permitted(environment, 'prepare_profile') ? button('prepare_profile', environment.id, text('prepare_tools', 'Add profile tools'), environment, 'prepare_profile', 'btn--ghost') : ''}${button('remove', environment.id, text(environment.source === 'system' ? 'detach' : 'remove', environment.source === 'system' ? 'Detach' : 'Remove'), environment, 'remove', 'btn--ghost')}</div></div>
        ${environment.message ? `<p class="development-message">${esc(environment.message)}</p>` : ''}
        <details class="development-subdetails development-env-details" data-dev-details="environment:${esc(environment.id)}"><summary>${label('details', 'Details')}</summary><dl><dt>${label('executable', 'Executable on this host')}</dt><dd><code>${esc(environment.executable)}</code></dd><dt>${label('target', 'Target')}</dt><dd>${esc(environment.target)}</dd><dt>${label('used_by', 'Used by projects')}</dt><dd>${uses.length ? uses.map(esc).join(', ') : label('unused', 'None')}</dd></dl></details></li>`;
    }).join('');
    const capabilitiesBlock = `<details class="development-subdetails" data-dev-details="provider:${esc(provider.id)}"><summary>${label('capabilities', 'Build capabilities')}</summary><p>${label('capabilities_note', 'These capabilities do not prove that an application was tested on a target.')}</p><dl>${capabilities}</dl></details>`;
    const body = noRuntimeNeeded
      ? `<p class="development-message">${prepareRule?.message ? esc(prepareRule.message) : esc(phase('ready'))}</p>${capabilitiesBlock}`
      : `${variantsRow}<ul class="development-environments">${environments}</ul><div class="development-chip-footer">${capabilitiesBlock}${canConfigure(provider) ? `<div class="development-actions"><button type="button" class="btn btn--sm btn--ghost" data-dev-action="configure" data-dev-id="${esc(provider.id)}" title="${esc(text('add', 'Add stack'))}"><span class="development-btn-text">${esc(t('agent.add', 'Add'))}</span></button></div>` : ''}</div>`;
    return `<details class="development-chip" data-provider="${esc(provider.id)}" data-dev-details="stack:${esc(provider.id)}"><summary class="development-chip-summary"><span class="development-dot${isReady ? ' development-dot--ready' : ''}" aria-hidden="true"></span><span class="development-chip-name">${esc(provider.name)}</span>${versionBadge}</summary><div class="development-chip-body">${body}</div></details>`;
  }).filter(Boolean).join('');
  const docker = catalog.docker;
  const dockerTarget = docker?.target || (docker?.os && docker?.arch ? `docker-${docker.os}-${docker.arch}` : '');
  const dockerStatus = ['not_found', 'unavailable', 'ready'].includes(docker?.status) ? docker.status : 'unknown';
  const dockerSpecs = docker ? [['version', docker.version], ['target', dockerTarget ? developmentTarget(dockerTarget, text).label : ''], ['docker_context', docker.context]].filter(([, value]) => value).map(([key, value]) => `<dt>${label(key, key)}</dt><dd>${esc(value)}</dd>`).join('') : '';
  const dockerChip = docker && docker.status !== 'not_found' ? `<details class="development-chip development-chip--docker" data-technology="docker" data-dev-details="stack:docker"><summary class="development-chip-summary"><span class="development-dot${dockerStatus === 'ready' ? ' development-dot--ready' : ''}" aria-hidden="true"></span><span class="development-chip-name">Docker</span>${dockerStatus === 'ready' && docker.version ? `<span class="development-chip-ver">${esc(docker.version)}</span>` : ''}</summary><div class="development-chip-body"><div class="development-chip-toolbar"><span class="development-provider-inline-note" data-docker-status="${esc(docker.status || 'unknown')}">${label(`docker_${dockerStatus}`, 'Docker status unavailable')}</span><div class="development-actions">${button('probe', 'multidex.docker', text('detect', 'Detect'), catalog, 'probe', 'btn--ghost')}</div></div>${docker.message ? `<p class="development-message development-message--subtle">${esc(docker.message)}</p>` : ''}<p class="development-message development-message--note">${label('docker_external', 'Managed outside Multidex. Detection does not install, start or switch the Docker engine.')}</p>${dockerSpecs ? `<dl class="development-docker-specs">${dockerSpecs}</dl>` : ''}</div></details>` : '';
  const chipsContent = providerChips + dockerChip;
  const activeOps = catalog.operations.filter(visibleOperation).map(operation => `<li class="development-operation" data-operation="${esc(operation.id)}"><div class="development-operation-main"><div>${active(operation) ? '<span class="btn-spinner" aria-hidden="true"></span> ' : ''}<strong>${esc(phase(operation.action))}</strong> ${esc(operation.provider_id || '')} · ${esc(phase(operation.state))}</div>${operation.origin || operation.project ? `<p>${label('origin', 'Requested from')}: ${esc(operation.origin || '—')}${operation.project ? ` · ${label('project', 'Project')}: ${esc(operation.project)}` : ''}</p>` : ''}<p>${esc(phase(operation.phase))}${Number.isFinite(operation.progress?.completed) && Number.isFinite(operation.progress?.total) && operation.progress.total > 0 ? ` · ${Math.min(100, Math.max(0, Math.floor(operation.progress.completed / operation.progress.total * 100)))}%` : ''}</p>${operation.error?.message ? `<p class="development-error">${esc(operation.error.message)}</p>` : ''}${operation.side_effect === 'unknown' ? `<p class="development-error">${label('unknown_outcome', 'Outcome unknown. Refresh to check the original request.')}</p>` : ''}</div>${operation.cancellable === true || active(operation) ? `<button type="button" class="btn btn--sm btn--ghost" data-dev-action="cancel" data-dev-id="${esc(operation.id)}" ${operation.cancellable === true && !blocked(keyFor('cancel', operation.id)) ? '' : 'disabled'}>${label('cancel', 'Cancel')}</button>` : ''}</li>`).join('');
  root.innerHTML = header + error + unknown + (chipsContent ? `<div class="development-chips">${chipsContent}</div>` : `<p class="development-message">${label(catalog.providers.length ? 'not_installed' : 'empty', catalog.providers.length ? 'No environment connected' : 'No stack providers available')}</p>`) + (activeOps ? `<ul class="development-operations">${activeOps}</ul>` : '');
  for (const detail of root.querySelectorAll('details')) detail.open = opened.has(detail.dataset.devDetails);
  if (focus?.devAction) [...root.querySelectorAll('[data-dev-action]')].find(node => node.dataset.devAction === focus.devAction && node.dataset.devId === focus.devId)?.focus({preventScroll: true});
  else if (focusedDetails) [...root.querySelectorAll('details')].find(node => node.dataset.devDetails === focusedDetails)?.querySelector('summary')?.focus({preventScroll: true});
}

async function run(name, id, path, body = {}, method = 'POST') {
  const key = keyFor(name, id); if (blocked(key)) return;
  generation++; clearTimeout(timer);
  actionError = '';
  const request_id = name === 'cancel' ? catalog.operations.find(operation => operation.id === id)?.request_id : createRequestID();
  const identity = {request_id, ...(name === 'cancel' ? {operation_id: id} : {})};
  pending.set(key, identity); persistRequests(); render();
  try {
    const operation = await api(method, endpoint + path, name === 'cancel' ? {} : {request_id, ...body});
    if (!operation?.id || operation.request_id !== request_id || name === 'cancel' && operation.id !== id) throw new Error(text('unknown_outcome', 'Outcome unknown. Refresh to check the original request.'));
    catalog.operations = [...catalog.operations.filter(item => item.id !== operation.id), operation];
    loadError = '';
  } catch (error) {
    if (!error.status || error.status >= 500) uncertain.set(key, identity);
    actionError = error.message;
  } finally { pending.delete(key); persistRequests(); render(); await loadDevelopmentEnvironments(); }
}

async function handleAction(name, id = '', opener) {
  if (name === 'refresh') return loadDevelopmentEnvironments();
  if (name === 'add') return openAddDialog('prepare', '', opener);
  if (name === 'probe' && permitted(catalog, 'probe')) return run(name, id, '/probe', id === 'multidex.docker' ? {provider_id: id} : {});
  const provider = catalog?.providers.find(item => item.id === id);
  if (name === 'configure' && provider && canConfigure(provider)) return openAddDialog(permitted(prepareOwner(provider), 'prepare') ? 'prepare' : 'attach', id, opener);
  if (['prepare', 'attach'].includes(name) && permitted(name === 'prepare' ? prepareOwner(provider) : provider, name)) return openAddDialog(name, id, opener);
  const environment = catalog?.environments.find(item => item.id === id);
  if (name === 'prepare_profile' && permitted(environment, name)) return openAddDialog('prepare', environment.provider_id, opener, environment.id);
  if (name === 'remove' && permitted(environment, 'remove')) {
    const accepted = await confirmDialog({title: text(environment.source === 'system' ? 'detach' : 'remove', environment.source === 'system' ? 'Detach' : 'Remove'),
      confirmLabel: text(environment.source === 'system' ? 'detach' : 'remove', environment.source === 'system' ? 'Detach' : 'Remove'), cancelLabel: text('cancel', 'Cancel'),
      icon: environment.source === 'system' ? 'unload' : 'delete',
      message: `${environment.version}\n${environment.executable}\n${text('used_by', 'Used by projects')}: ${(environment.used_by || []).join(', ') || text('unused', 'None')}\n${environment.source === 'system' ? text('detach_note', 'System files will remain on disk.') : environment.source === 'composite' ? text('remove_tools_note', 'Only the added tools will be removed. The runtime will remain on disk.') : text('remove_note', 'Only this managed environment will be removed.')}`, opener});
    if (accepted && permitted(catalog.environments.find(item => item.id === id), 'remove')) return run(name, id, `/environments/${encodeURIComponent(id)}`, {}, 'DELETE');
  }
  if (name === 'set_default' && permitted(environment, 'set_default') && !blocked(keyFor(name, id))) {
    const key = keyFor(name, id); pending.set(key, {}); generation++; render();
    try { await api('PUT', endpoint + '/preferences', {revision: catalog.revision, defaults: {...catalog.preferences?.defaults, [environment.provider_id]: id}}); }
    catch (error) { actionError = error.message; }
    finally { pending.delete(key); await loadDevelopmentEnvironments(); }
  }
  const operation = catalog?.operations.find(item => item.id === id);
  if (name === 'cancel' && operation?.cancellable === true) return run(name, id, `/operations/${encodeURIComponent(id)}/cancel`);
}

function openAddDialog(mode = 'prepare', providerID = '', openingControl = document.activeElement, baseEnvironmentID = '') {
  document.getElementById('developmentAddDialog')?.remove();
  const opener = openingControl, openerKey = {...opener?.dataset}, dialog = document.createElement('dialog');
  dialog.id = 'developmentAddDialog'; dialog.className = 'development-dialog'; dialog.setAttribute('aria-labelledby', 'developmentAddTitle');
  // Freeze this choice list while open; a background scan cannot reorder it.
  const allProviders = catalog.providers.slice();
  const missingProviders = [], installedProviders = [];
  for (const provider of allProviders) {
    const envs = catalog.environments.filter(environment => environment.provider_id === provider.id);
    if (isNoRuntime(provider, envs) && provider.id !== providerID) continue;
    if (envs.length) installedProviders.push(provider);
    else missingProviders.push(provider);
  }
  const providers = [...missingProviders, ...installedProviders];
  const fixedProvider = Boolean(providerID && providers.some(provider => provider.id === providerID));
  const missingDocker = !fixedProvider && catalog.docker?.status === 'not_found';
  const dockerNote = catalog.docker;
  const dockerTarget = dockerNote?.target || (dockerNote?.os && dockerNote?.arch ? `docker-${dockerNote.os}-${dockerNote.arch}` : '');
  const dockerSpecs = dockerNote ? [['version', dockerNote.version], ['target', dockerTarget ? developmentTarget(dockerTarget, text).label : ''], ['docker_context', dockerNote.context]].filter(([, value]) => value).map(([key, value]) => `<dt>${label(key, key)}</dt><dd>${esc(value)}</dd>`).join('') : '';
  const missingChips = !fixedProvider && (missingProviders.length || missingDocker)
    ? `<div class="development-missing-strip"><span class="development-missing-label">${label('not_installed', 'No environment connected')}</span><div class="development-missing-chips">${missingProviders.map(provider => `<button type="button" class="development-missing-chip" data-pick-provider="${esc(provider.id)}"><span class="development-dot" aria-hidden="true"></span><span>${esc(provider.name)}</span></button>`).join('')}${missingDocker ? `<button type="button" class="development-missing-chip" data-pick-docker="multidex.docker"><span class="development-dot" aria-hidden="true"></span><span>Docker</span></button>` : ''}</div></div>`
    : '';
  const dockerPanel = missingDocker
    ? `<div class="development-docker-panel" data-technology="docker" hidden><p class="development-provider-inline-note" data-docker-status="${esc(dockerNote.status || 'not_found')}">${label('docker_not_found', 'Docker CLI not found')}</p>${dockerNote.message ? `<p class="development-message development-message--subtle">${esc(dockerNote.message)}</p>` : ''}<p class="development-message development-message--note">${label('docker_external', 'Managed outside Multidex. Detection does not install, start or switch the Docker engine.')}</p>${dockerSpecs ? `<dl class="development-docker-specs">${dockerSpecs}</dl>` : ''}</div>`
    : '';
  dialog.innerHTML = `<form method="dialog"><div class="development-dialog-header"><h3 id="developmentAddTitle">${label('add', 'Add stack')}</h3><button type="button" class="modal-close" data-close aria-label="${label('cancel', 'Cancel')}">&times;</button></div><div class="development-dialog-body"><input type="hidden" name="method" value="${esc(mode)}"><div class="development-builtin-panel">${missingChips}<label class="development-provider-choice">${label('stack', 'Stack')}<select name="provider">${providers.map(provider => `<option value="${esc(provider.id)}">${esc(provider.name)}</option>`).join('')}</select></label><div class="development-mode-switch" role="group"><button type="button" class="development-mode-btn" data-method-choice="prepare">${label('prepare', 'Prepare')}</button><button type="button" class="development-mode-btn" data-method-choice="attach">${label('attach', 'Connect existing')}</button></div><label class="development-profile-choice">${label('implementation', 'Implementation')}<select name="profile"></select></label><label class="development-base-choice">${label('base_environment', 'Existing runtime')}<select name="base_environment"></select></label><label class="development-version-choice">${label('version', 'Version (optional)')}<input type="text" name="version" autocomplete="off"></label><label class="development-path-choice">${label('executable', 'Executable on this host')}<input type="text" name="executable" autocomplete="off" spellcheck="false"></label>${dockerPanel}</div><div class="development-custom-strip">${providers.length || missingDocker ? `<button type="button" class="btn btn--sm btn--ghost development-custom-back" data-method-back hidden>&larr; ${label('stack', 'Stack')}</button>` : ''}<button type="button" class="btn btn--sm btn--ghost" data-method-choice="agent">${label('create_agent', 'Create with the agent')}</button><button type="button" class="btn btn--sm btn--ghost" data-method-choice="import">${label('import', 'Import provider QBOX')}</button></div><label class="development-agent-choice">${label('describe_stack', 'Describe the stack to add')}<textarea name="description" rows="3"></textarea></label><p class="development-message" role="status"></p></div><div class="development-dialog-footer"><button type="button" class="btn btn--sm btn--ghost" data-close data-close-cancel>${label('cancel', 'Cancel')}</button><button type="submit" class="btn btn--sm">${label('continue', 'Continue')}</button></div></form>`;
  document.body.append(dialog);
  const form = dialog.querySelector('form'), methodInput = form.elements.method, providerSelect = form.elements.provider, baseChoice = form.querySelector('.development-base-choice'), builtinPanel = form.querySelector('.development-builtin-panel'), customStrip = form.querySelector('.development-custom-strip'), backBtn = form.querySelector('[data-method-back]'), dockerPanelEl = form.querySelector('.development-docker-panel'), dockerPickBtn = form.querySelector('[data-pick-docker]'), submit = form.querySelector('[type="submit"]'), status = form.querySelector('[role="status"]');
  let lastBuiltinMode = ['prepare', 'attach'].includes(mode) ? mode : 'prepare';
  if (fixedProvider) providerSelect.value = providerID;
  else {
    const firstUsable = providers.find(provider => canConfigure(provider)) || providers[0];
    if (firstUsable) providerSelect.value = firstUsable.id;
  }
  const resolveBuiltinMode = (provider, preferred) => {
    if (!provider) return 'agent';
    if (preferred === 'prepare' && !permitted(prepareOwner(provider), 'prepare') && permitted(provider, 'attach')) return 'attach';
    if (preferred === 'attach' && !permitted(provider, 'attach') && permitted(prepareOwner(provider), 'prepare')) return 'prepare';
    return preferred;
  };
  if (!providers.length) methodInput.value = ['import', 'agent'].includes(mode) ? mode : missingDocker ? 'docker' : 'agent';
  else if (['prepare', 'attach'].includes(mode) && !baseEnvironmentID) methodInput.value = resolveBuiltinMode(providers.find(provider => provider.id === providerSelect.value), mode);
  if (['prepare', 'attach'].includes(methodInput.value)) lastBuiltinMode = methodInput.value;
  const profileSelections = new Map(), baseSelections = new Map(), bases = providers.flatMap(provider => profileBases(provider.id));
  if (baseEnvironmentID) { profileSelections.set(providerID, 'multidex.php/composer-http'); baseSelections.set(providerID, baseEnvironmentID); }
  const refresh = () => {
    const method = methodInput.value, isCustom = ['import', 'agent'].includes(method), isDocker = method === 'docker';
    const provider = providers.find(item => item.id === providerSelect.value), profileSelect = form.elements.profile;
    const previous = profileSelections.get(provider?.id) || (!permitted(provider, 'prepare') && bases.some(environment => environment.provider_id === provider?.id) ? 'multidex.php/composer-http' : '');
    const providerProfiles = provider?.profiles || [];
    profileSelect.replaceChildren(...providerProfiles.map(profile => { const option = document.createElement('option'); option.value = profile.id; option.textContent = providerProfiles.length > 1 ? profileVariantText(provider, profile) : (profile.name || profile.id); return option; }));
    if ([...profileSelect.options].some(option => option.value === previous)) profileSelect.value = previous;
    profileSelections.set(provider?.id, profileSelect.value);
    const baseSelect = form.elements.base_environment, eligible = profileSelect.value === 'multidex.php/composer-http' ? bases.filter(environment => environment.provider_id === provider?.id) : [];
    const candidates = [...(permitted(provider, 'prepare') ? [{id:'', version:text('new_environment', 'Prepare a new runtime')}] : []), ...eligible];
    baseSelect.replaceChildren(...candidates.map(environment => { const option = document.createElement('option'); option.value = environment.id; option.textContent = environment.id ? `${environment.version} · ${environment.executable}` : environment.version; return option; }));
    if (candidates.some(environment => environment.id === baseSelections.get(provider?.id))) baseSelect.value = baseSelections.get(provider?.id);
    const selectedBase = eligible.find(environment => environment.id === baseSelect.value);
    if (eligible.length) baseSelections.set(provider?.id, baseSelect.value);
    builtinPanel.hidden = isCustom || (!providers.length && !isDocker);
    customStrip.hidden = fixedProvider && !isCustom;
    customStrip.classList.toggle('is-custom-active', isCustom);
    if (backBtn) backBtn.hidden = !isCustom || (!providers.length && !missingDocker);
    for (const chip of form.querySelectorAll('[data-pick-provider]')) {
      const selectedChip = !isDocker && chip.dataset.pickProvider === providerSelect.value;
      chip.classList.toggle('is-selected', selectedChip);
      chip.setAttribute('aria-pressed', String(selectedChip));
    }
    if (dockerPickBtn) {
      dockerPickBtn.classList.toggle('is-selected', isDocker);
      dockerPickBtn.setAttribute('aria-pressed', String(isDocker));
    }
    if (dockerPanelEl) dockerPanelEl.hidden = !isDocker;
    const prepareRule = action(prepareOwner(provider), 'prepare'), attachRule = action(provider, 'attach');
    for (const btn of form.querySelectorAll('[data-method-choice]')) {
      const choice = btn.dataset.methodChoice, activeChoice = choice === method;
      btn.setAttribute('aria-pressed', String(activeChoice));
      if (choice === 'prepare' || choice === 'attach') {
        const choiceRule = choice === 'prepare' ? prepareRule : attachRule;
        btn.classList.toggle('is-active', activeChoice);
        btn.disabled = !choiceRule?.allowed;
        btn.title = choiceRule?.message || btn.textContent;
      } else {
        btn.classList.toggle('btn--ghost', !activeChoice);
      }
    }
    for (const [selector, show] of [
      ['.development-provider-choice', !isDocker && providers.length > 0],
      ['.development-mode-switch', !isDocker && providers.length > 0],
      ['.development-profile-choice', method === 'prepare' && providerProfiles.length > 1],
      ['.development-base-choice', method === 'prepare' && eligible.length > 0],
      ['.development-version-choice', method === 'prepare' && !selectedBase],
      ['.development-path-choice', method === 'attach'],
      ['.development-agent-choice', method === 'agent'],
    ]) form.querySelector(selector).hidden = !show;
    const rule = method === 'prepare' && selectedBase ? action(selectedBase, 'prepare_profile') : action(provider, method);
    submit.textContent = isDocker ? text('detect', 'Detect') : text('continue', 'Continue');
    submit.disabled = isDocker
      ? (!permitted(catalog, 'probe') || blocked(keyFor('probe', 'multidex.docker')))
      : (['prepare', 'attach'].includes(method) && (!rule?.allowed || blocked(keyFor(method, provider?.id || ''))));
    status.textContent = isDocker ? '' : (rule?.message || (method === 'agent' ? text('agent_note', 'A separate conversation will open. Review and send the request there.') : method === 'import' ? text('import_note', 'The normal package installer will verify and install the provider.') : ''));
  };
  const selectMethod = next => {
    if (['prepare', 'attach'].includes(next)) lastBuiltinMode = next;
    methodInput.value = next;
    refresh();
    if (next === 'attach') form.elements.executable.focus();
    else if (next === 'agent') form.elements.description.focus();
  };
  const selectProvider = id => {
    providerSelect.value = id;
    const chosen = providers.find(provider => provider.id === id);
    if (['prepare', 'attach', 'docker'].includes(methodInput.value)) {
      methodInput.value = resolveBuiltinMode(chosen, methodInput.value === 'docker' ? lastBuiltinMode : methodInput.value);
      lastBuiltinMode = methodInput.value;
    }
    refresh();
  };
  providerSelect.addEventListener('change', () => selectProvider(providerSelect.value));
  for (const chip of form.querySelectorAll('[data-pick-provider]')) chip.addEventListener('click', () => {
    if (['import', 'agent', 'docker'].includes(methodInput.value)) methodInput.value = lastBuiltinMode;
    selectProvider(chip.dataset.pickProvider);
  });
  dockerPickBtn?.addEventListener('click', () => selectMethod('docker'));
  for (const btn of form.querySelectorAll('[data-method-choice]')) btn.addEventListener('click', () => { if (!btn.disabled) selectMethod(btn.dataset.methodChoice); });
  backBtn?.addEventListener('click', () => {
    const chosen = providers.find(provider => provider.id === providerSelect.value);
    selectMethod(providers.length ? resolveBuiltinMode(chosen, lastBuiltinMode) : 'docker');
  });
  form.elements.profile.addEventListener('change', () => { profileSelections.set(providerSelect.value, form.elements.profile.value); refresh(); });
  form.elements.base_environment.addEventListener('change', () => { baseSelections.set(providerSelect.value, form.elements.base_environment.value); refresh(); });
  for (const closeBtn of form.querySelectorAll('[data-close]')) closeBtn.addEventListener('click', () => dialog.close());
  let backdropPressed = false;
  dialog.addEventListener('pointerdown', event => { backdropPressed = event.target === dialog; });
  dialog.addEventListener('click', event => { if (backdropPressed && event.target === dialog) dialog.close(); backdropPressed = false; });
  const relabel = () => {
    form.querySelector('h3').textContent = text('add', 'Add stack');
    const missingLabel = form.querySelector('.development-missing-label');
    if (missingLabel) missingLabel.textContent = text('not_installed', 'No environment connected');
    for (const [name, key, fallback] of [['provider', 'stack', 'Stack'], ['profile', 'implementation', 'Implementation'], ['base_environment', 'base_environment', 'Existing runtime'], ['version', 'version', 'Version (optional)'], ['executable', 'executable', 'Executable on this host'], ['description', 'describe_stack', 'Describe the stack to add']]) form.elements[name].parentElement.firstChild.textContent = text(key, fallback);
    for (const [value, key, fallback] of [['prepare', 'prepare', 'Prepare'], ['attach', 'attach', 'Connect existing'], ['import', 'import', 'Import provider QBOX'], ['agent', 'create_agent', 'Create with the agent']]) {
      const btn = form.querySelector(`[data-method-choice="${value}"]`);
      if (btn) btn.textContent = text(key, fallback);
    }
    if (dockerPanelEl) {
      const st = dockerPanelEl.querySelector('[data-docker-status]');
      if (st) st.textContent = text('docker_not_found', 'Docker CLI not found');
      const note = dockerPanelEl.querySelector('.development-message--note');
      if (note) note.textContent = text('docker_external', 'Managed outside Multidex. Detection does not install, start or switch the Docker engine.');
    }
    if (backBtn) backBtn.innerHTML = `&larr; ${label('stack', 'Stack')}`;
    form.querySelector('[data-close-cancel]').textContent = text('cancel', 'Cancel');
    form.querySelector('.modal-close')?.setAttribute('aria-label', text('cancel', 'Cancel'));
    refresh();
  };
  document.addEventListener('mdx:lang-changed', relabel);
  dialog.addEventListener('close', () => {
    document.removeEventListener('mdx:lang-changed', relabel); dialog.remove();
    const restore = opener?.isConnected ? opener : [...(host()?.querySelectorAll('[data-dev-action]') || [])].find(node => node.dataset.devAction === openerKey.devAction && node.dataset.devId === openerKey.devId);
    restore?.focus({preventScroll: true});
  });
  form.addEventListener('submit', async event => {
    event.preventDefault(); if (submit.disabled) return;
    const method = methodInput.value, provider = providerSelect.value;
    if (method === 'docker') { dialog.close(); await run('probe', 'multidex.docker', '/probe', {provider_id: 'multidex.docker'}); return; }
    if (method === 'import') {
      const input = document.createElement('input'); input.type = 'file'; input.accept = '.qbox';
      input.hidden = true; document.body.append(input);
      input.addEventListener('change', () => { const file = input.files?.[0]; input.remove(); if (file) void installStackProvider(file).then(() => loadDevelopmentEnvironments()); }, {once:true});
      input.addEventListener('cancel', () => input.remove(), {once:true});
      dialog.close(); input.click(); return;
    }
    if (method === 'agent') {
      const description = form.elements.description.value.trim(); if (!description) { form.elements.description.focus(); return; }
      submit.disabled = true;
      try { await startDevelopmentConversation(description); dialog.close(); }
      catch (error) { status.textContent = error.message; submit.disabled = false; }
      return;
    }
    const payload = {provider_id: provider};
    if (method === 'prepare' && form.elements.profile.value) payload.profile_id = form.elements.profile.value;
    if (method === 'prepare' && !baseChoice.hidden && form.elements.base_environment.value) payload.environment_id = form.elements.base_environment.value;
    if (method === 'attach') { payload.executable = form.elements.executable.value.trim(); if (!payload.executable) { form.elements.executable.focus(); return; } }
    else if (!payload.environment_id && form.elements.version.value.trim()) payload.version = form.elements.version.value.trim();
    dialog.close(); await run(method, provider, `/${method}`, payload);
  });
  refresh(); dialog.showModal();
  if (methodInput.value === 'agent') form.elements.description.focus();
  else if (!builtinPanel.hidden) providerSelect.focus();
  else form.querySelector('[data-method-choice="import"]')?.focus();
}
