import { api, listen } from '../api.js';
import { showToast } from '../components/toast.js';
import { reportDependencyError } from '../components/package-dependencies.js';
import { t } from '../i18n.js';
import { currentSection } from '../router.js';
import { esc, setEl } from '../util.js';
import { waitForModuleStatus, waitForModuleStopped, MODULE_READY_TIMEOUT_MS, requestModuleStart, requestModuleStop, stopModuleAfterFailedStart } from './module-wait.js';
import { clearPending, effectiveState, hasPending, reconcilePending, setPending, setVerifyRunning } from './module-state.js';
import { getModuleIcon, openAppAPIModal, openVersionsModal } from './apps.js';
import { getModuleMetadata, moduleDisplayName } from './module-metadata.js';
import { bindModuleSharing, paintModuleSharing } from './module-sharing.js';
import { currentModuleStatus, readModuleStatus } from './module-status.js';
import { openAppPermissionsModal, refreshPermissionButtons } from './app-permissions.js';
import { formatFriendlyError } from './friendly-errors.js';

let currentLogsModule = null;
let moduleLoadGeneration = 0;
let sectionOpen = false;
let rowPlaces = null;

export function initModulesSection() {
  // ONE render path: any lifecycle event refreshes the whole table from
  // /api/v1/status through the unified effectiveState resolver. Point mutations
  // of badges/buttons are gone — they were the source of surfaces drifting
  // apart and buttons flickering through intermediate looks.
  listen('module_status_changed', (event) => {
    if (event.payload?.status === 'uninstalled') clearPending(event.payload.name);
  });
  listen('module_uninstalled', (event) => {
    clearPending(event.payload?.name);
  });
  // Keep the unified effective-state resolver in sync with verification.
  listen('startup_verify', (event) => {
    applyVerifyState(!!event.payload?.running, event.payload?.autostart);
  });
  document.getElementById('logsModalClose')?.addEventListener('click', closeLogsModal);
  document.getElementById('logsModalRefresh')?.addEventListener('click', () => {
    if (currentLogsModule) fetchAndShowLogs(currentLogsModule);
  });
  document.getElementById('logsModal')?.addEventListener('click', (e) => {
    if (e.target.id === 'logsModal') closeLogsModal();
  });
  document.getElementById('modules-list')?.addEventListener('click', event => {
    const run = event.target.closest('.btn-run');
    if (run) (run.classList.contains('btn-stop') ? stopModule : startModule)(run.dataset.app);
  });
  document.addEventListener('mdx:module-metadata-changed', refreshModuleLabels);
  document.addEventListener('mdx:lang-changed', refreshModuleLabels);
  document.addEventListener('mdx:section-changed', () => {
    const open = currentSection() === 'modules';
    if (open && !sectionOpen) {
      rowPlaces = null;
      const known = currentModuleStatus();
      if (known) renderModules(modulesOf(known));
    }
    sectionOpen = open;
  });
}

// Running modules come first, each part by name. While the section is open every row keeps its place.
function inTableOrder(modules) {
  const on = module => ['running', 'starting'].includes(effectiveState(module));
  const byName = (a, b) => moduleDisplayName(a).localeCompare(moduleDisplayName(b), undefined, {sensitivity: 'base', numeric: true});
  rowPlaces ??= new Map([...modules].sort((a, b) => on(b) - on(a) || byName(a, b)).map((module, place) => [module.name, place]));
  const place = module => rowPlaces.get(module.name) ?? rowPlaces.size;
  return [...modules].sort((a, b) => place(a) - place(b) || byName(a, b));
}

function modulesOf(status) {
  const modules = status.modules || [];
  return Array.isArray(modules) ? modules : Object.values(modules);
}

export async function loadModules(snapshot = null) {
  const generation = ++moduleLoadGeneration;
  try {
    const data = currentModuleStatus(snapshot || await readModuleStatus());
    if (generation !== moduleLoadGeneration) return;
    // A window opened mid-verification learns the state from this snapshot;
    // later loads heal any startup_verify event missed during reconnect.
    applyVerifyState(!!(data.verify && data.verify.running), data.verify?.autostart);
    const list = modulesOf(data);
    reconcilePending(list);
    renderModules(list);
  } catch (e) {
    if (generation !== moduleLoadGeneration) return;
    console.error('loadModules error:', e);
  }
}

function refreshModuleLabels() {
  document.querySelectorAll('.module-row[data-name]').forEach(row => {
    const metadata = getModuleMetadata(row.dataset.name);
    if (!metadata) return;
    const label = row.querySelector('.module-display-name');
    const nameText = moduleDisplayName(metadata);
    if (label && label.textContent !== nameText) label.textContent = nameText;
    const version = row.querySelector('.module-cell-version');
    const versionText = metadata.version ? `v${metadata.version}` : '—';
    if (version && version.textContent !== versionText) version.textContent = versionText;
    const download = row.querySelector('.btn-download');
    if (download) for (const name of ['title', 'aria-label']) download.setAttribute(name, downloadLabel(metadata));
  });
  if (currentLogsModule) renderLogsTitle();
}

function renderLogsTitle() {
  const title = document.getElementById('logsModalTitle');
  const label = `${moduleDisplayName(currentLogsModule)} — ${t('modal.logs', 'Logs')}`;
  if (title && title.textContent !== label) title.textContent = label;
}

// The startup pass state feeds the unified resolver only — the table itself
// is NOT dimmed: autostart rows already explain themselves by rendering as
// starting, and every control keeps working (a Start click jumps the
// verification queue server-side).
function applyVerifyState(running, autostart) {
  setVerifyRunning(running, autostart);
}

function renderModules(modules) {
  const list  = document.getElementById('modules-list');
  const empty = document.getElementById('modules-empty');
  if (!list) return;

  modules = inTableOrder(modules);
  if (!modules.length) {
    list.innerHTML = '';
    empty?.classList.remove('hidden');
    return;
  }
  empty?.classList.add('hidden');

  list.innerHTML = `
<table class="modules-table">
  <thead>
    <tr>
      <th>${t('engine.col_module', 'Module')}</th><th>${t('engine.col_run', 'Run')}</th><th>${t('engine.col_version', 'Version')}</th><th>${t('engine.col_port', 'Port')}</th><th>${t('engine.col_pid', 'PID')}</th><th>${t('engine.col_auto', 'Auto')}</th><th class="modules-table-actions">${t('engine.col_actions', 'Actions')}</th><th class="module-cell-sharing" title="${esc(t('sharing.shared_apps_desc', 'Toggle which archived apps are offered to other instances. Only enabled apps appear in your public catalog.'))}">${t('sharing.title', 'Sharing')}</th>
    </tr>
  </thead>
  <tbody>${modules.map(m => moduleRowHTML(m)).join('')}</tbody>
</table>`;

  modules.forEach(m => {
    const row = document.querySelector(`.module-row[data-name="${CSS.escape(m.name)}"]`);
    if (!row) return;
    row.querySelector('.btn-api')  ?.addEventListener('click', () => openAppAPIModal(m.name));
    row.querySelector('.btn-permissions')?.addEventListener('click', event => openAppPermissionsModal(m.name,event.currentTarget));
    row.querySelector('.btn-logs') ?.addEventListener('click', () => openLogsModal(m.name));
    row.querySelector('.btn-versions')?.addEventListener('click', () => openVersionsModal(m.name));
    bindModuleSharing(row);
  });

  paintModuleSharing();
  refreshPermissionButtons();
  updateCounters();
}

const busy = state => ['starting', 'stopping', 'deleting', 'installing'].includes(state);

// One button for both ways, dimmed until the app has arrived. The state itself is its tooltip.
function runButtonHTML(name, state) {
  const start = t('engine.btn_start', 'Start'), stop = t('engine.btn_stop', 'Stop');
  const on = state === 'running' || state === 'stopping';
  return `<button class="btn btn--sm btn-run ${on ? 'btn--danger btn-stop' : 'btn--success btn-start'}" data-app="${esc(name)}" data-state="${esc(state)}" data-other="${esc(on ? start : stop)}" title="${esc(t(`engine.status_${state}`, state.toUpperCase()))}"${busy(state) ? ' disabled' : ''}><span class="btn-label">${esc(on ? stop : start)}</span></button>`;
}

function downloadLabel(m) {
  return `${t('engine.btn_download', 'Download')}${m.version ? ` v${m.version}` : ''} (.qbox)`;
}

function moduleRowHTML(m) {
  const state      = effectiveState(m);
  const isBusy     = busy(state);
  const version    = m.version ? `v${esc(m.version)}` : '—';
  const port       = m.port ? `<b>${m.port}</b>` : '—';
  const pid        = m.pid  ? `<b>${m.pid}</b>`  : '—';
  const auto       = m.autostart
    ? '<span class="auto-dot" title="Autostart enabled">●</span>'
    : '<span class="auto-off">—</span>';
  const permissions = esc(t('engine.btn_permissions', 'Permissions'));
  const download = esc(downloadLabel(m));
  const pendingPermissions = m.api?.pending_permissions ?? m.api?.pending_consents ?? 0;

  return `
<tr class="module-row" data-name="${esc(m.name)}">
  <td class="module-name"><span class="module-name-content"><span class="module-row-icon" aria-hidden="true">${getModuleIcon(m.name, m.version)}</span><span class="module-display-name" title="${esc(m.name)}">${esc(moduleDisplayName(m))}</span></span></td>
  <td>${runButtonHTML(m.name, state)}</td>
  <td class="module-cell-version">${version}</td>
  <td class="module-cell-num">${port}</td>
  <td class="module-cell-num">${pid}</td>
  <td class="module-cell-auto">${auto}</td>
  <td>
    <div class="module-actions">
      <button class="btn btn--sm btn-api${m.api && m.api.error ? ' btn--danger' : ''}"${m.api && m.api.enabled ? '' : ' disabled'} title="API"><span class="btn-label">API</span></button>
      <button class="btn btn--sm btn-permissions" data-module="${esc(m.name)}" data-i18n-title="engine.btn_permissions" title="${permissions}"><span class="btn-label" data-i18n="engine.btn_permissions">${permissions}</span><span class="permission-count"${pendingPermissions > 0 ? '' : ' hidden'}>${esc(pendingPermissions)}</span></button>
      <button class="btn btn--sm btn-logs"><span class="btn-label">${t('engine.btn_logs', 'Logs')}</span></button>
      <button class="btn btn--sm btn-versions"${isBusy ? ' disabled' : ''}><span class="btn-label">${t('engine.btn_versions', 'Versions')}</span></button>
      <button class="btn btn--sm btn-download" data-app="${esc(m.name)}" data-version="${esc(m.version || '')}" title="${download}" aria-label="${download}"${isBusy ? ' disabled' : ''}><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14" aria-hidden="true"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" y1="15" x2="12" y2="3"/></svg></button>
    </div>
  </td>
  <td class="module-cell-sharing"><input type="checkbox" class="module-share" data-app="${esc(m.name)}" aria-label="${esc(`${t('sharing.title', 'Sharing')}: ${moduleDisplayName(m)}`)}"></td>
</tr>`;
}


// The button changes in the click and on arrival; the table waits for a status request.
function paintRun(name, state) {
  const button = document.querySelector(`.btn-run[data-app="${CSS.escape(name)}"]`);
  if (button) button.outerHTML = runButtonHTML(name, state);
  updateCounters();
}

async function startModule(name) {
  if (hasPending(name)) return;
  setPending(name, 'starting');
  paintRun(name, 'starting');
  let startAccepted = false;
  try {
    try {
      await requestModuleStart(name);
      startAccepted = true;
    } catch (startErr) {
      if (startErr?.status === 400 && /already running or starting/i.test(String(startErr?.message || ''))) {
        startAccepted = false;
      } else {
        throw startErr;
      }
    }
    showToast(`Starting ${name}`, 'info');
    await waitForModuleStatus(name, 'running', MODULE_READY_TIMEOUT_MS);
    clearPending(name);
    paintRun(name, 'running');
    await refreshModuleState();
    showToast(`${name} started`, 'success');
  } catch (e) {
    const dependencyFailure = reportDependencyError(e);
    if (!dependencyFailure && startAccepted && !e?.hostError && !e?.statusReadFailed) await stopModuleAfterFailedStart(name);
    clearPending(name);
    await refreshModuleState();
    if (!dependencyFailure) showToast(`Start failed: ${formatFriendlyError(e, t)}`, 'error');
  }
}

async function stopModule(name) {
  if (hasPending(name)) return;
  setPending(name, 'stopping');
  paintRun(name, 'stopping');
  try {
    await requestModuleStop(name);
    const left = await waitForModuleStopped(name, 10000);
    clearPending(name);
    if (left) paintRun(name, left.status);
    await refreshModuleState();
    showToast(`Stopped ${name}`, 'info');
  } catch (e) {
    clearPending(name);
    await refreshModuleState();
    showToast(`Stop failed: ${formatFriendlyError(e, t)}`, 'error');
  }
}

function openLogsModal(name) {
  currentLogsModule = name;
  renderLogsTitle();
  document.getElementById('logsModal')?.classList.remove('hidden');
  fetchAndShowLogs(name);
}

function closeLogsModal() {
  document.getElementById('logsModal')?.classList.add('hidden');
  currentLogsModule = null;
}

async function fetchAndShowLogs(name) {
  const content = document.getElementById('logsModalContent');
  if (!content) return;
  content.textContent = t('home.loading', 'Loading...');
  try {
    const data = await api('GET', `/api/v1/modules/${encodeURIComponent(name)}/logs`);
    if (name !== currentLogsModule) return;
    const lines = data.logs || [];
    content.textContent = lines.length ? lines.join('\n') : '(no logs yet)';
    content.scrollTop = content.scrollHeight;
  } catch (e) {
    if (name !== currentLogsModule) return;
    content.textContent = formatFriendlyError(e, t);
  }
}

async function refreshModuleState() {
  await window.__APP__?.refreshState?.({ sharing: true });
}

function updateCounters() {
  const rows    = document.querySelectorAll('.module-row');
  const running = document.querySelectorAll('.btn-run[data-state="running"]').length;
  setEl('engineRunningCount', running);
  setEl('engineTotalCount', rows.length);
}
