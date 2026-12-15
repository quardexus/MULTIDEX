import { api, listen } from '../api.js';
import {choosePackageExecution} from './module-execution.js';
import { savePackageResponse, getPackageSaveState, requestPackageSaveStatus, createPackageSaveFeedback } from './package-save.js';
import { bindText, t, unbindText } from '../i18n.js';
import { esc, formatName } from '../util.js';
import { showToast } from '../components/toast.js';
import { getModuleIcon, groupModuleEntries, loadApps, moduleTypeTitle, scheduleModuleIconRefresh } from './apps.js';
import { renderAppBadges, appCompatibility } from './badges.js';
import { moduleDisplayName, moduleMetadataSnapshot } from './module-metadata.js';
import { bindPublisherName, bindPublisherVerification } from './publisher-label.js';
import { formatFriendlyError } from './friendly-errors.js';

// Factory store address, used when no default has been loaded/saved yet so the
// Reset button always restores a usable URL instead of blanking the field.
const FACTORY_STORE_URL = 'https://multidex.quardexus.com';
let _defaultStoreUrl = '';
let _sourceTrustResolve = null;
let _peerExportListGeneration = 0;
let _peerExportDetailGeneration = 0;
let _peerExportListLoading = false;
let _peerExportSelected = '';
let _peerExportWrites = 0;
let _peerExportRefreshPending = false;
let _peerExportRestoreFocus = null;
let _sharingLoadGeneration = 0;
let _remoteCatalogGeneration = 0;
let _installedVersionsGeneration = 0;
const _remoteInstalls = new Set();

export function initSharingSection() {
  document.getElementById('sharingEnabledSetting')?.addEventListener('change', saveSharingEnabled);
  document.getElementById('btn-load-remote-store')?.addEventListener('click', loadRemoteCatalog);
  document.getElementById('btn-save-store-url')?.addEventListener('click', saveStoreUrl);
  document.getElementById('btn-reset-store-url')?.addEventListener('click', resetStoreUrl);

  document.getElementById('peer-export-peer')?.addEventListener('change', (event) => {
    _peerExportSelected = event.target.value || '';
    _peerExportRefreshPending = false;
    _peerExportRestoreFocus = null;
    void loadPeerExportDetails(_peerExportSelected);
  });
  listen('peer_paired', loadPeerExports);
  listen('peer_removed', loadPeerExports);
  listen('bus_registry_changed', refreshSelectedPeerExports);
  listen('bus_grant_changed', ({ payload }) => {
    const fingerprint = peerFingerprintFromGrant(payload);
    if (fingerprint !== undefined && (!fingerprint || fingerprint === _peerExportSelected)) {
      refreshSelectedPeerExports();
    }
  });
  document.addEventListener('mdx:lang-changed', refreshSelectedPeerExports);
  document.addEventListener('mdx:lang-changed', refreshRemoteInstalledState);
  document.addEventListener('mdx:module-metadata-changed', refreshRemoteInstalledState);

  initSourceTrustDialog();
}

function settleSourceTrustDialog(action) {
  const modal = document.getElementById('sourceTrustModal');
  modal?.classList.add('hidden');
  const resolve = _sourceTrustResolve;
  _sourceTrustResolve = null;
  if (resolve) resolve(action);
}

function initSourceTrustDialog() {
  const modal = document.getElementById('sourceTrustModal');
  if (!modal || modal.dataset.ready === '1') return;
  modal.dataset.ready = '1';
  document.getElementById('sourceTrustCancel')?.addEventListener('click', () => settleSourceTrustDialog('cancel'));
  document.getElementById('sourceTrustClose')?.addEventListener('click', () => settleSourceTrustDialog('cancel'));
  document.getElementById('sourceTrustOnce')?.addEventListener('click', () => settleSourceTrustDialog('install_once'));
  document.getElementById('sourceTrustAllow')?.addEventListener('click', () => settleSourceTrustDialog('trust_and_install'));
  modal.addEventListener('click', (event) => {
    if (event.target === modal) settleSourceTrustDialog('cancel');
  });
  document.addEventListener('keydown', (event) => {
    if (event.key === 'Escape' && !modal.classList.contains('hidden')) {
      event.preventDefault();
      settleSourceTrustDialog('cancel');
    }
  });
}

function requestSourceTrustDecision(details) {
  const source = details?.source;
  const candidate = details?.candidate;
  if (!source?.pubkey || !source?.fingerprint || !candidate?.sha256 ||
      !candidate?.author_pubkey || !candidate?.author_fingerprint) return Promise.resolve('cancel');
  // There can be only one install decision dialog. Resolve an older pending
  // request safely before showing the new verified identity.
  if (_sourceTrustResolve) settleSourceTrustDialog('cancel');
  setText('sourceTrustName', source.name || t('sharing.unknown_source', 'Unknown source'));
  setText('sourceTrustFingerprint', source.fingerprint);
  // An attested publisher reads "@name".
  bindPublisherName(document.getElementById('sourceTrustAuthor'), { account: candidate.author_account, name: candidate.author_name });
  bindPublisherVerification(document.getElementById('sourceTrustIdentityNote'), { account: candidate.author_account, signatureVerified: true });
  setText('sourceTrustAuthorFingerprint', candidate.author_fingerprint);
  setText('sourceTrustCandidateDigest', candidate.sha256);
  setText('sourceTrustURL', source.base_url || '—');
  document.getElementById('sourceTrustChanged')?.classList.toggle('hidden', !source.key_changed);
  const modal = document.getElementById('sourceTrustModal');
  if (!modal) return Promise.resolve('cancel');
  modal.classList.remove('hidden');
  setTimeout(() => document.getElementById('sourceTrustCancel')?.focus(), 0);
  return new Promise(resolve => { _sourceTrustResolve = resolve; });
}

export async function loadSharing() {
  // Peer exports are an independent admin surface. A transient peer or grant
  // failure must not hide the ordinary package-sharing controls.
  void loadPeerExports();
  const generation = ++_sharingLoadGeneration;
  try {
    const currentSharing = await api('GET', '/api/v1/sharing');
    if (generation !== _sharingLoadGeneration) return;
    setText('sharingLocalUrl', currentSharing.local_store_url || '—');
    setText('sharingArchivePath', currentSharing.archive_path || '—');

    const enabled = document.getElementById('sharingEnabledSetting');
    if (enabled) enabled.checked = !!currentSharing.enabled;

    renderSharedApps(currentSharing.apps || [], !!currentSharing.enabled, currentSharing.groups || []);

    _defaultStoreUrl = currentSharing.default_store_url || '';
    applyStoreSource();
  } catch (e) {
    if (generation !== _sharingLoadGeneration) return;
    console.error('loadSharing error:', e);
    showToast(`Sharing load failed: ${formatFriendlyError(e, t)}`, 'error');
  }
}

function peerExportNodes() {
  return {
    select: document.getElementById('peer-export-peer'),
    status: document.getElementById('peer-export-status'),
    host: document.getElementById('peer-export-tools'),
  };
}

function setPeerExportStatus(status, key, fallback, isError = false) {
  if (!status) return;
  if (key) {
    status.dataset.i18n = key;
    status.dataset.i18nDefault = fallback;
    status.textContent = t(key, fallback);
  } else {
    delete status.dataset.i18n;
    delete status.dataset.i18nDefault;
    status.textContent = '';
  }
  status.classList.toggle('api-contract-error', isError);
}

function peerFingerprintFromGrant(payload) {
  if (typeof payload?.fingerprint === 'string') return payload.fingerprint;
  const principal = typeof payload?.principal === 'string' ? payload.principal : '';
  if (!principal.startsWith('peer:')) return undefined;
  return principal.slice(5).split('/', 1)[0];
}

function refreshSelectedPeerExports() {
  _peerExportRefreshPending = true;
  flushPeerExportRefresh();
}

function flushPeerExportRefresh() {
  if (!_peerExportRefreshPending || _peerExportWrites > 0 || _peerExportListLoading || !_peerExportSelected) return;
  _peerExportRefreshPending = false;
  void loadPeerExportDetails(_peerExportSelected);
}

function rememberPeerExportFocus(fingerprint) {
  const { host } = peerExportNodes();
  const active = document.activeElement;
  if (!host || !fingerprint || !active || !host.contains(active) ||
      !active.classList?.contains('peer-export-action')) return;
  _peerExportRestoreFocus = {
    fingerprint,
    app: active.dataset.app || '',
    tool: active.dataset.tool || '',
  };
}

function restorePeerExportFocus(actions, fingerprint, fallback) {
  const restore = _peerExportRestoreFocus;
  if (!restore) return;
  _peerExportRestoreFocus = null;
  const { host, select } = peerExportNodes();
  const active = document.activeElement;
  // Do not steal focus if the user moved elsewhere while the request was in flight.
  if (active && active !== document.body && !host?.contains(active)) return;
  if (restore.fingerprint !== fingerprint) {
    (fallback || select)?.focus();
    return;
  }
  const target = actions.find(button =>
    button.dataset.app === restore.app && button.dataset.tool === restore.tool);
  (target || fallback || select)?.focus();
}

function peerExportRetryButton(key, fallback) {
  return `<button class="btn btn--sm btn--ghost peer-export-retry" type="button" ` +
    `data-i18n="${esc(key)}">${esc(t(key, fallback))}</button>`;
}

function validPeerList(payload) {
  return (payload?.peers || [])
    .filter(peer => typeof peer?.fingerprint === 'string' && peer.fingerprint)
    .sort((left, right) => (left.name || left.fingerprint).localeCompare(right.name || right.fingerprint));
}

export async function loadPeerExports() {
  const { select, status, host } = peerExportNodes();
  if (!select || !status || !host) return;
  const generation = ++_peerExportListGeneration;
  const previous = _peerExportSelected || select.value;
  rememberPeerExportFocus(previous);
  ++_peerExportDetailGeneration;
  _peerExportListLoading = true;
  select.disabled = true;
  host.setAttribute('aria-busy', 'true');
  setPeerExportStatus(status, 'sharing.peer_loading', 'Loading Multidex instances…');
  try {
    const payload = await api('GET', '/api/v1/p2p/peers');
    if (generation !== _peerExportListGeneration) return;
    const peers = validPeerList(payload);
    if (!peers.length) {
      _peerExportSelected = '';
      _peerExportRefreshPending = false;
      select.replaceChildren();
      host.replaceChildren();
      setPeerExportStatus(status, 'sharing.peer_none', 'No other Multidex instances found');
      restorePeerExportFocus([], previous, status);
      return;
    }
    select.innerHTML = peers.map(peer => {
      const name = peer.name || peer.fingerprint;
      const suffix = peer.fingerprint.slice(-8);
      return `<option value="${esc(peer.fingerprint)}">${esc(name)} · ${esc(suffix)}</option>`;
    }).join('');
    _peerExportSelected = peers.some(peer => peer.fingerprint === previous) ? previous : peers[0].fingerprint;
    select.value = _peerExportSelected;
    select.disabled = false;
    _peerExportRefreshPending = false;
    await loadPeerExportDetails(_peerExportSelected);
  } catch (error) {
    if (generation !== _peerExportListGeneration) return;
    console.error('loadPeerExports error:', error);
    _peerExportSelected = '';
    _peerExportRefreshPending = false;
    host.innerHTML = peerExportRetryButton('sharing.peer_retry', 'Try again');
    const retry = host.querySelector('.peer-export-retry');
    retry?.addEventListener('click', loadPeerExports);
    setPeerExportStatus(status, 'sharing.peer_load_failed', 'Couldn’t load Multidex instances', true);
    restorePeerExportFocus([], previous, retry);
  } finally {
    if (generation === _peerExportListGeneration) {
      _peerExportListLoading = false;
      host.setAttribute('aria-busy', 'false');
      flushPeerExportRefresh();
    }
  }
}

async function loadPeerExportDetails(fingerprint) {
  const { status, host } = peerExportNodes();
  if (!status || !host || !fingerprint) return;
  rememberPeerExportFocus(fingerprint);
  const generation = ++_peerExportDetailGeneration;
  host.setAttribute('aria-busy', 'true');
  setPeerExportStatus(status, 'sharing.peer_loading', 'Loading Multidex instances…');
  try {
    const payload = await api('GET', `/api/v1/p2p/exports/${encodeURIComponent(fingerprint)}`);
    if (generation !== _peerExportDetailGeneration || fingerprint !== _peerExportSelected) return;
    renderPeerExportApps(host, payload?.apps || [], fingerprint);
    setPeerExportStatus(status, '', '');
  } catch (error) {
    if (generation !== _peerExportDetailGeneration || fingerprint !== _peerExportSelected) return;
    console.error('loadPeerExportDetails error:', error);
    host.innerHTML = peerExportRetryButton('sharing.peer_retry', 'Try again');
    const retry = host.querySelector('.peer-export-retry');
    retry?.addEventListener('click', refreshSelectedPeerExports);
    setPeerExportStatus(status, 'sharing.peer_load_failed', 'Couldn’t load Multidex instances', true);
    restorePeerExportFocus([], fingerprint, retry);
  } finally {
    if (generation === _peerExportDetailGeneration) host.setAttribute('aria-busy', 'false');
  }
}

function peerExportStateCopy(state) {
  switch (state) {
  case 'all':
    return { label: t('sharing.peer_state_all', 'Full access'), className: 'peer-export-state--all' };
  case 'partial':
    return { label: t('sharing.peer_state_partial', 'Some access'), className: 'peer-export-state--partial' };
  case 'none':
    return { label: t('sharing.peer_state_none', 'No access'), className: '' };
  default:
    throw new Error(`invalid peer export state ${JSON.stringify(state)}`);
  }
}

function renderPeerExportApps(host, apps, fingerprint) {
  if (!apps.length) {
    host.innerHTML = `<div class="api-empty" data-i18n="sharing.peer_tools_none">${esc(t('sharing.peer_tools_none', 'Nothing is available to share'))}</div>`;
    restorePeerExportFocus([], fingerprint);
    return;
  }
  host.innerHTML = apps.map(app => {
    if (typeof app?.app !== 'string' || !app.app || !Array.isArray(app.tools)) {
      throw new Error('invalid peer export application');
    }
    return `
      <section class="peer-export-app" data-app="${esc(app.app)}">
        <div class="peer-export-app-title">${esc(app.title || formatName(app.app))}</div>
        ${app.tools.map(tool => {
          if (typeof tool?.name !== 'string' || !tool.name) throw new Error('invalid peer export tool');
          const state = peerExportStateCopy(tool.state);
          const allow = tool.state === 'none';
          const action = allow ? t('sharing.peer_allow', 'Allow') : t('sharing.peer_revoke', 'Remove access');
          const effect = tool.side_effects === 'write' ? 'write' : 'read';
          const effectLabel = effect === 'write'
            ? t('sharing.peer_effect_write', 'Can make changes')
            : t('sharing.peer_effect_read', 'Can view data');
          const description = tool.description
            ? `<div class="peer-export-tool-desc">${esc(tool.description)}</div>`
            : '';
          return `
            <div class="peer-export-tool">
              <div class="peer-export-tool-main">
                <div class="peer-export-tool-title">
                  ${esc(tool.title || formatName(tool.name))}
                  <span class="peer-export-tool-name">${esc(app.app)}.${esc(tool.name)}</span>
                </div>
                ${description}
                <div class="peer-export-tool-meta">
                  <span class="api-effect api-effect--${effect}">${esc(effectLabel)}</span>
                  <span class="peer-export-state ${state.className}">${esc(state.label)}</span>
                </div>
              </div>
              <button class="btn btn--sm btn--ghost peer-export-action" type="button"
                data-app="${esc(app.app)}" data-tool="${esc(tool.name)}"
                data-effect="${effect}" data-allowed="${allow}"
                aria-label="${esc(action)}: ${esc(app.app)}.${esc(tool.name)}">${esc(action)}</button>
            </div>`;
        }).join('')}
      </section>`;
  }).join('');
  const actions = [...host.querySelectorAll('.peer-export-action')];
  actions.forEach(button => button.addEventListener('click', () => savePeerExport(button)));
  restorePeerExportFocus(actions, fingerprint);
}

async function savePeerExport(button) {
  const fingerprint = _peerExportSelected;
  const app = button.dataset.app || '';
  const tool = button.dataset.tool || '';
  const allowed = button.dataset.allowed === 'true';
  if (!fingerprint || !app || !tool) return;
  if (allowed && button.dataset.effect === 'write' &&
      !window.confirm(t('sharing.peer_write_confirm', 'This also allows apps from this Multidex to make changes. Continue?'))) {
    return;
  }
  button.disabled = true;
  _peerExportWrites++;
  try {
    await api('PUT', `/api/v1/p2p/exports/${encodeURIComponent(fingerprint)}`, { app, tool, allowed });
    if (_peerExportSelected === fingerprint) _peerExportRefreshPending = true;
    showToast(t('sharing.peer_saved', 'Access updated'), 'success');
  } catch (error) {
    console.error('savePeerExport error:', error);
    showToast(t('sharing.peer_save_failed', 'Couldn’t update access'), 'error');
  } finally {
    _peerExportWrites--;
    button.disabled = false;
    flushPeerExportRefresh();
  }
}

function renderSharedApps(apps, sharingEnabled, groups) {
  const list = document.getElementById('sharing-apps-list');
  if (!list) return;

  if (!apps.length) {
    list.classList.remove('module-groups-host');
    list.innerHTML = `<div style="color:var(--muted);font-family:Rajdhani,sans-serif;font-size:13px">${t('sharing.no_archived', 'No archived apps yet — install an app to make it shareable.')}</div>`;
    return;
  }

  const row = (app) => {
    const label = esc(moduleDisplayName(app));
    const archived = app.archived !== false;
    const exportLabel = app.installed_version ? `Export installed v${app.installed_version} (.qbox)` : 'Export .qbox';
    const exportBtn = archived
      ? `<button class="btn btn--sm share-app-export" data-app="${esc(app.name)}" title="${esc(exportLabel)}" aria-label="${esc(exportLabel)}">
           <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="13" height="13"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" y1="15" x2="12" y2="3"/></svg>
         </button>`
      : '';
    const control = archived
      ? `<input type="checkbox" class="share-app-toggle" data-app="${esc(app.name)}" ${app.shared ? 'checked' : ''} ${sharingEnabled ? '' : 'disabled'} title="Share this app with other instances">`
      : `<span class="badge" title="Package not archived yet — reinstall to archive it">not packaged</span>`;
    return `
      <div class="info-row" style="align-items:center">
        <span class="info-label" style="display:flex;align-items:center;gap:8px">
          <span style="display:inline-flex;width:18px;height:18px">${getModuleIcon(app.name, app.version)}</span>
          ${label}
          ${app.version ? `<span class="app-card-version-value">v${esc(app.version)}</span>` : ''}
        </span>
        <span style="display:inline-flex;align-items:center;gap:10px">
          ${exportBtn}
          ${control}
        </span>
      </div>`;
  };

  // Same headings as the Modules section, custom groups included.
  const sections = groupModuleEntries(apps, groups);
  list.classList.add('module-groups-host');
  list.innerHTML = sections.map(({ group, title, entries }) => `
    <section class="module-group" data-group="${esc(group.id)}">
      <div class="module-group-heading">
        <span>${esc(title)}</span>
        <span class="module-group-count">${entries.length}</span>
      </div>
      ${entries.map(row).join('')}
    </section>
  `).join('');

  if (!sharingEnabled) {
    list.insertAdjacentHTML('afterbegin',
      '<div style="color:var(--muted);font-family:Rajdhani,sans-serif;font-size:12px;margin-bottom:8px">Enable "Allow app sharing" above to publish these apps.</div>');
  }

  list.querySelectorAll('.share-app-toggle').forEach((toggle) => {
    toggle.addEventListener('change', () => toggleAppShared(toggle));
  });
  list.querySelectorAll('.share-app-export').forEach((btn) => {
    btn.addEventListener('click', () => exportApp(btn));
  });
}

async function exportApp(btn) {
  const name = btn.dataset.app;
  if (getPackageSaveState()?.blocked) {
    requestPackageSaveStatus(); showToast(t('package_save.busy'), 'warning'); return;
  }
  const showResult = saved => {
    if (saved.state === 'completed') showToast(`${formatName(name)}: ${t('package_save.completed')}`, 'success');
    else if (saved.state === 'requested') showToast(t('package_save.requested'), 'info');
    else if (saved.state === 'unknown') showToast(t('package_save.unknown'), 'warning');
    else if (saved.state === 'failed') showToast(`${t('package_save.failed')}: ${saved.code}`, 'error');
  };
  const feedback = createPackageSaveFeedback(btn, {
    setBusy: busy => { btn.disabled = busy; }, onLateResult: showResult,
    refreshLabel: t('modal.refresh'), unknownLabel: t('package_save.unknown'),
  });
  btn.disabled = true;
  try {
    const resp = await fetch(`/api/v1/sharing/export/${encodeURIComponent(name)}`, { cache: 'no-store' });
    if (!resp.ok) {
      const detail = await resp.json().catch(() => null);
      throw new Error(detail?.error || `HTTP ${resp.status}`);
    }
    const dispo = resp.headers.get('Content-Disposition') || '';
    const m = dispo.match(/filename="?([^";]+)"?/);
    const suggested = ((m && m[1]) || `${name}.qbox`).replace(/\.qdex$/i, '.qbox');
    const filename = /\.qbox$/i.test(suggested) ? suggested : `${suggested}.qbox`;
    showResult(await savePackageResponse(resp, filename, { onState: feedback.onState }));
  } catch (err) {
    showToast(`${t(err.code === 'save_busy' ? 'package_save.busy' : 'package_save.failed')}: ${err.message}`, 'error');
  } finally {
    feedback.finish();
  }
}

async function toggleAppShared(toggle) {
  const name = toggle.dataset.app;
  const shared = toggle.checked;
  try {
    await api('PUT', `/api/v1/sharing/apps/${encodeURIComponent(name)}`, { shared });
    showToast(`${formatName(name)} ${shared ? 'is now shared' : 'is no longer shared'}`, 'success');
  } catch (err) {
    toggle.checked = !shared;
    showToast(`Could not update sharing for ${formatName(name)}: ${formatFriendlyError(err, t)}`, 'error');
  }
}

function applyStoreSource() {
  const urlInput = document.getElementById('remoteStoreUrl');
  if (!urlInput) return;
  if (!urlInput.value) {
    urlInput.value = _defaultStoreUrl || FACTORY_STORE_URL;
  }
}

async function resetStoreUrl() {
  const urlInput = document.getElementById('remoteStoreUrl');
  if (!urlInput) return;
  // Reset means the FACTORY address — not the saved custom default, which is
  // exactly what the user is trying to get rid of. It also applies right
  // away, so a Load click straight after already talks to the default
  // catalog without a separate Save step.
  urlInput.value = FACTORY_STORE_URL;
  try {
    await api('PUT', '/api/v1/sharing/settings', { default_store_url: FACTORY_STORE_URL });
    _defaultStoreUrl = FACTORY_STORE_URL;
    showToast('Default store URL restored', 'success');
  } catch (err) {
    showToast(`Reset failed: ${formatFriendlyError(err, t)}`, 'error');
  }
}

async function saveSharingEnabled(e) {
  try {
    await api('PUT', '/api/v1/sharing/settings', { enabled: e.target.checked });
    showToast(e.target.checked ? 'Sharing enabled' : 'Sharing disabled', 'success');

    await loadSharing();
  } catch (err) {
    e.target.checked = !e.target.checked;
    showToast(`Could not save sharing: ${formatFriendlyError(err, t)}`, 'error');
  }
}

async function saveStoreUrl() {
  const input = document.getElementById('remoteStoreUrl');
  const url = input?.value?.trim();
  if (!url) {
    showToast('Enter a URL first', 'error');
    return;
  }
  try {
    await api('PUT', '/api/v1/sharing/settings', { default_store_url: url });
    _defaultStoreUrl = url; // keep Reset in sync with the freshly-saved default
    showToast('Default store URL saved', 'success');
  } catch (err) {
    showToast(`Save failed: ${formatFriendlyError(err, t)}`, 'error');
  }
}

let _installedVersions = new Map();
let _installedProviderVersions = new Map();

async function fetchInstalledVersions() {
  const generation = ++_installedVersionsGeneration;
  // A provider is installed in Stack Manager, not the application registry.
  // Fetch both independently so a failed optional catalogue cannot erase apps.
  const providers = api('GET', '/api/v1/development/stacks').then(catalog => {
    if (generation !== _installedVersionsGeneration) return;
    _installedProviderVersions = new Map((catalog.provider_packages || [])
      .filter(item => item.name && item.version && item.provider_id && /^[a-f0-9]{64}$/.test(item.sha256 || ''))
      .map(item => [item.name, item.version]));
  }).catch(() => {});
  try {
    if (moduleMetadataSnapshot() !== null) return;
    const mods = await api('GET', '/api/v1/modules');
    if (generation !== _installedVersionsGeneration || moduleMetadataSnapshot() !== null) return;
    _installedVersions = new Map();
    for (const mod of mods) {
      if (mod.version) _installedVersions.set(mod.name, mod.version);
    }
  } catch (_) {} finally { await providers; }
}

async function loadRemoteCatalog() {
  const generation = ++_remoteCatalogGeneration;
  const input = document.getElementById('remoteStoreUrl');
  const baseUrl = input?.value?.trim() || '';

  const button = document.getElementById('btn-load-remote-store');
  if (button) button.disabled = true;
  setStatus('connecting', `Connecting to ${baseUrl || _defaultStoreUrl || 'default store'}...`);

  try {
    await fetchInstalledVersions();
    const payload = {};
    if (baseUrl) payload.base_url = baseUrl;
    const data = await api('POST', '/api/v1/sharing/remote-catalog', payload);
    if (generation !== _remoteCatalogGeneration) return;
    const products = data.products || [];
    setStatus('connected', `Connected — ${products.length} app${products.length !== 1 ? 's' : ''} available`);
    renderRemoteCatalog(products);
    showToast('Remote catalog loaded', 'success');
  } catch (err) {
    if (generation !== _remoteCatalogGeneration) return;
    const friendly = formatFriendlyError(err, t);
    setStatus('error', `Connection failed: ${friendly}`);
    showToast(`Remote catalog failed: ${friendly}`, 'error');
  } finally {
    if (button && generation === _remoteCatalogGeneration) button.disabled = false;
  }
}

function installedVersions() {
  const modules = moduleMetadataSnapshot();
  const result = new Map(modules === null ? _installedVersions : modules.map(module => [module.name, module.version]));
  for (const [name, version] of _installedProviderVersions) result.set(name, version);
  return result;
}

// Match qdex's strict SemVer precedence. Store versions are package versions,
// not the more permissive shell-update tags; numeric components need not fit
// a JavaScript Number. Build metadata never makes a release newer.
function remoteVersion(value) {
  if (typeof value !== 'string' || value.length > 128) return null;
  const match = /^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$/.exec(value);
  if (!match || match[0] !== value) return null;
  const pre = match[4] ? match[4].split('.') : [];
  if (pre.some(id => /^0[0-9]+$/.test(id))) return null;
  return {core: match.slice(1, 4), pre};
}

function remoteVersionNewer(candidate, installed) {
  const a = remoteVersion(candidate), b = remoteVersion(installed);
  if (!a || !b) return false;
  const numeric = (x, y) => x.length === y.length ? (x === y ? 0 : x > y ? 1 : -1) : x.length > y.length ? 1 : -1;
  for (let i = 0; i < 3; i++) {
    const order = numeric(a.core[i], b.core[i]);
    if (order) return order > 0;
  }
  if (!a.pre.length || !b.pre.length) return !a.pre.length && !!b.pre.length;
  for (let i = 0; i < Math.min(a.pre.length, b.pre.length); i++) {
    const x = a.pre[i], y = b.pre[i];
    if (x === y) continue;
    const nx = /^[0-9]+$/.test(x), ny = /^[0-9]+$/.test(y);
    return nx && ny ? numeric(x, y) > 0 : nx !== ny ? !nx : x > y;
  }
  return a.pre.length > b.pre.length;
}

function remoteInstallState(product, versions) {
  const latest = product.releases?.[0], installed = versions.get(product.name) || '';
  const hasInstalled = versions.has(product.name);
  const update = hasInstalled && !!latest && remoteVersionNewer(latest.version, installed);
  const compat = appCompatibility(product);
  const canAddOS = !!latest && !!remoteVersion(latest.version) && (!hasInstalled || update) && compat.status === 'incompatible' && latest.source?.status === 'included';
  const available = !!latest && !!remoteVersion(latest.version) && (!hasInstalled || update) && compat.status !== 'incompatible';
  const badges = (hasInstalled ? `<span class="badge badge--installed" title="v${esc(installed)}">${t('sharing.badge_installed', 'installed')}</span>` : '') +
    (update ? ` <span class="badge badge--update" title="Installed: v${esc(installed)}">update</span>` : '');
  if (canAddOS) {
    return {badges, disabled: false, mode: 'add_os', label: t('sharing.add_os_support', 'Add OS support')};
  }
  return {badges, disabled: !available, mode: 'install',
    label: hasInstalled && !update ? t('sharing.installed', 'Installed') : hasInstalled ? t('update.update', 'Update') : t('sharing.install', 'Install')};
}

// Keep the number outside the ellipsized caption, including live language
// changes: binding text to the button itself would remove both child spans.
function remoteInstallLabel(button, render, pct = null) {
  let label = button.querySelector('.remote-install-label');
  let percent = button.querySelector('.remote-install-percent');
  if (!label || !percent) {
    unbindText(button);
    label = document.createElement('span');
    label.className = 'remote-install-label';
    percent = document.createElement('span');
    percent.className = 'remote-install-percent';
    percent.dir = 'ltr';
    button.replaceChildren(label, percent);
  }
  percent.hidden = pct === null;
  percent.textContent = pct === null ? '' : ` ${pct}%`;
  bindText(label, translate => {
    const caption = render(translate);
    button.title = caption + (pct === null ? '' : ` ${pct}%`);
    return caption;
  });
}

function remoteProgressCaption(phase, translate = t) {
  const caption = phase === 'verifying'
    ? translate('sharing.verifying', 'Verifying…')
    : phase === 'installing'
      ? translate('sharing.installing', 'Installing...')
      : translate('sharing.downloading', 'Downloading…');
  // CSS adds the one ellipsis when the word is actually clipped. Keeping a
  // decorative ellipsis in the translation can produce two adjacent markers.
  return caption.replace(/\s*(?:\.{3}|…)+\s*$/u, '');
}

function lockRemoteInstallWidth(button) {
  // Measure with the real font, uppercase transformation, letter spacing and
  // padding. No font/network wait is allowed to hold up the install request.
  const measure = button.cloneNode(false);
  measure.removeAttribute('id');
  measure.setAttribute('aria-hidden', 'true');
  measure.style.cssText = 'position:fixed;visibility:hidden;pointer-events:none;width:max-content;min-width:0;max-width:none;transition:none';
  const label = document.createElement('span');
  label.className = 'remote-install-label';
  const percent = document.createElement('span');
  percent.className = 'remote-install-percent';
  percent.textContent = ' 100%';
  measure.append(label, percent);
  document.body.append(measure);
  try {
    let width = button.getBoundingClientRect().width;
    for (const phase of ['downloading', 'verifying', 'installing']) {
      label.textContent = remoteProgressCaption(phase);
      width = Math.max(width, measure.getBoundingClientRect().width);
    }
    button.style.width = `${Math.ceil(width)}px`;
  } finally {
    measure.remove();
  }
}

function refreshRemoteInstalledState() {
  const grid = document.getElementById('remote-store-list');
  if (!grid?._products) return;
  const versions = installedVersions();
  grid.querySelectorAll('.app-card-large[data-product-idx]').forEach(card => {
    const product = grid._products[Number(card.dataset.productIdx)];
    if (!product) return;
    const state = remoteInstallState(product, versions);
    const badges = card.querySelector('.remote-installed-state');
    if (badges && badges.innerHTML !== state.badges) badges.innerHTML = state.badges;
    const button = card.querySelector('.install-remote-app');
    if (!button || _remoteInstalls.has(product.name)) return;
    button.disabled = state.disabled;
    button.classList.toggle('btn--success', state.mode !== 'add_os');
    button.dataset.actionMode = state.mode;
    remoteInstallLabel(button, () => state.label);
  });
}

function setStatus(type, message) {
  const el = document.getElementById('remote-store-status');
  if (!el) return;
  el.style.display = 'block';
  el.className = type === 'error' ? 'remote-store-status--error' : 'remote-store-status--connected';
  el.textContent = message;
  if (type === 'connecting') {
    el.style.borderColor = 'rgba(0,247,255,.1)';
    el.style.color = 'var(--muted)';
  }
}

function renderRemoteCatalog(products) {
  const grid = document.getElementById('remote-store-list');
  if (!grid) return;
  if (!products.length) {
    grid._products = [];
    grid.classList.remove('module-groups-host');
    grid.innerHTML = `<div style="color:var(--muted);font-family:Rajdhani,sans-serif;font-size:13px">${t('sharing.none_found', 'No shared apps found on this store')}</div>`;
    return;
  }

  const versions = installedVersions();
  const card = (product) => {
    const idx = products.indexOf(product);
    const latest = (Array.isArray(product.releases) ? product.releases : [])[0];
    const hasRelease = !!latest;
    const state = remoteInstallState(product, versions);

    return `
      <div class="app-card-large app-card-large--store" data-product-idx="${idx}">
        <div class="app-card-info">
          <div class="remote-card-head">
            <div class="app-card-icon">${getModuleIcon(product.name)}</div>
            <div class="remote-card-titles">
              <div class="app-card-name">${esc(moduleDisplayName(product))} <span class="remote-installed-state">${state.badges}</span></div>
              <div class="app-card-meta">
                <span class="dot dot--${hasRelease ? 'green' : 'gray'}"></span>
                ${hasRelease ? t('sharing.latest', 'Latest available') : t('sharing.no_releases', 'No releases')}
                <span class="module-type-badge module-type-badge--${esc(product.type || 'app')}"><span class="module-type-badge-label">${esc(moduleTypeTitle(product.type))}</span></span>
              </div>
            </div>
          </div>
          <div class="app-card-actions app-card-actions--stacked">
            <button class="btn btn--sm ${state.mode === 'add_os' ? '' : 'btn--success '}install-remote-app" ${(state.disabled || _remoteInstalls.has(product.name)) ? 'disabled' : ''} data-product-idx="${idx}" data-action-mode="${state.mode}" title="${esc(state.label)}"><span class="remote-install-label">${esc(state.label)}</span><span class="remote-install-percent" dir="ltr" hidden></span></button>
            ${hasRelease ? `<span class="app-card-size"${Number.isFinite(latest.size) && latest.size > 0 ? '' : ' data-i18n="package.size_unknown"'}>${Number.isFinite(latest.size) && latest.size > 0 ? formatSize(latest.size) : esc(t('package.size_unknown', 'Size unknown'))}</span>` : ''}
          </div>
          ${renderAppBadges(product)}
          ${hasRelease ? `
          <div class="app-card-version-row">
            <span class="app-card-version-label" data-i18n="cfg.version">${esc(t('cfg.version', 'Version'))}</span>
            <span class="app-card-version-value">${versions.has(product.name) && versions.get(product.name) !== latest.version ? `v${esc(versions.get(product.name))} → ` : ''}v${esc(latest.version)}</span>
          </div>` : ''}
        </div>
      </div>`;
  };

  // A peer publishes the kind, not our local group assignments, so the store
  // splits into the system groups derived from it.
  const sections = groupModuleEntries(products, []);
  grid.classList.add('module-groups-host');
  grid.innerHTML = sections.map(({ group, title, entries }) => `
    <section class="module-group" data-group="${esc(group.id)}">
      <div class="module-group-heading">
        <span>${esc(title)}</span>
        <span class="module-group-count">${entries.length}</span>
      </div>
      <div class="apps-grid apps-grid--large module-group-grid">${entries.map(card).join('')}</div>
    </section>
  `).join('');

  grid._products = products;

  grid.querySelectorAll('.install-remote-app').forEach(button => {
    button.addEventListener('click', () => {
      const pidx = parseInt(button.dataset.productIdx);
      const product = products[pidx];
      const release = product?.releases?.[0];
      if (!release) {
        showToast('No release available for this app', 'error');
        return;
      }
      if (button.dataset.actionMode === 'add_os') {
        pullRemoteSourceForOS(product, release, button);
      } else {
        installRemote(product, release, button);
      }
    });
  });
}

async function pullRemoteSourceForOS(product, release, button) {
  if (_remoteInstalls.has(product.name)) return;
  const state = remoteInstallState({...product, releases: [release]}, installedVersions());
  if (state.disabled || state.mode !== 'add_os') return;
  const name = product.display_name || product.name;
  const url = downloadUrlFor(product, release);
  if (!url) {
    showToast('No download URL for this version', 'error');
    return;
  }
  const origText = button.textContent;
  let off = () => {};
  _remoteInstalls.add(product.name);
  const progressLabel = (phase, pct = null) => remoteInstallLabel(button, translate => remoteProgressCaption(phase, translate), pct);
  try {
    lockRemoteInstallWidth(button);
    button.disabled = true;
    button.classList.add('installing-progress');
    button.style.setProperty('--dl', '0%');
    progressLabel('downloading');
    showToast(t('sharing.pulling_source', 'Downloading sources for {app}...').replace('{app}', `${name} v${release.version}`), 'info');
    const total = Number(release.size) || 0;
    try {
      off = listen('sharing_install', ({ payload }) => {
        if (!payload || payload.url !== url) return;
        let pct = typeof payload.pct === 'number' && Number.isFinite(payload.pct) ? payload.pct : null;
        if (pct === null && total > 0 && payload.received) pct = Math.floor(payload.received * 100 / total);
        if (pct !== null) {
          pct = Math.max(0, Math.min(100, Math.floor(pct)));
          button.style.setProperty('--dl', `${pct}%`);
        }
        progressLabel(payload.phase, pct);
      });
    } catch (progressErr) {
      console.warn('Remote source pull progress is unavailable:', progressErr);
    }
    let sourceDecision = null;
    let pulledData;
    for (;;) {
      const payload = { url };
      if (release.sha256) payload.sha256 = release.sha256;
      if (sourceDecision) Object.assign(payload, sourceDecision);
      try {
        pulledData = await api('POST', '/api/v1/sharing/pull-source', payload, 120_000);
        break;
      } catch (err) {
        if (err?.code !== 'source_trust_required' || !err?.details?.source) throw err;
        button.classList.remove('installing-progress');
        button.style.removeProperty('--dl');
        remoteInstallLabel(button, translate => translate('sharing.source_decision_required', 'Source approval required'));
        const action = await requestSourceTrustDecision(err.details);
        if (action === 'cancel') {
          button.disabled = false;
          remoteInstallLabel(button, () => origText);
          return;
        }
        sourceDecision = {
          source_action: action,
          source_pubkey: err.details.source.pubkey,
          source_fingerprint: err.details.source.fingerprint,
          source_candidate_sha256: err.details.candidate.sha256,
        };
        button.classList.add('installing-progress');
        button.style.setProperty('--dl', '0%');
        progressLabel('downloading');
      }
    }
    const prompt = t(
      'sharing.add_os_prompt',
      'Add support for this OS from the included sources, preserving the existing builds for other platforms if the required stack is available on this system.'
    );
    await window.__APP__?.editAppVersion?.(pulledData.app, pulledData.version, pulledData.channel || '', prompt);
  } catch (err) {
    const message = formatFriendlyError(err?.name === 'AbortError'
      ? 'request timed out after 120 seconds'
      : err, t);
    showToast(`Source download failed: ${message}`, 'error');
    button.disabled = false;
    button.classList.remove('installing-progress');
    button.style.removeProperty('--dl');
    remoteInstallLabel(button, () => origText);
  } finally {
    off();
    button.classList.remove('installing-progress');
    button.style.removeProperty('--dl');
    button.style.removeProperty('width');
    unbindText(button);
    _remoteInstalls.delete(product.name);
    refreshRemoteInstalledState();
  }
}

// The server resolves bare qbox-store domains and /api/v1/store Multidex peers,
// then rewrites every release to the verified download base. Keeping that
// decision server-side prevents the catalog and install paths from drifting.
function downloadUrlFor(product, release) {
  return release.download_url || '';
}

async function installRemote(product, release, button) {
  if (_remoteInstalls.has(product.name)) return;
  // Metadata may have changed since this tile was rendered. The server also
  // checks the actual installed version under its mutation lock.
  if (remoteInstallState({...product, releases: [release]}, installedVersions()).disabled) return;
  const name = product.display_name || product.name;
  const url = downloadUrlFor(product, release);
  if (!url) {
    showToast('No download URL for this version', 'error');
    return;
  }
  const origText = button.textContent;
  let off = () => {};
  _remoteInstalls.add(product.name);
  const progressLabel = (phase, pct = null) => remoteInstallLabel(button, translate => remoteProgressCaption(phase, translate), pct);

  try {
    lockRemoteInstallWidth(button);
    button.disabled = true;
    button.classList.add('installing-progress');
    button.style.setProperty('--dl', '0%');
    progressLabel('installing');
    showToast(`Installing ${name} v${release.version}...`, 'info');

    const total = Number(release.size) || 0;
    // Progress is an enhancement, never a prerequisite for installation. In
    // particular, a closed/broken EventSource must not throw before fetch()
    // starts and leave the button disabled forever at 0%.
    try {
      off = listen('sharing_install', ({ payload }) => {
        if (!payload || payload.url !== url) return;
        let pct = typeof payload.pct === 'number' && Number.isFinite(payload.pct) ? payload.pct : null;
        if (pct === null && total > 0 && payload.received) pct = Math.floor(payload.received * 100 / total);
        if (pct !== null) {
          pct = Math.max(0, Math.min(100, Math.floor(pct)));
          button.style.setProperty('--dl', `${pct}%`);
        }
        progressLabel(payload.phase, pct);
      });
    } catch (progressErr) {
      console.warn('Remote install progress is unavailable:', progressErr);
    }

    let sourceDecision = null, execution = null;
    let installedData;
    for (;;) {
      const payload = { url };
      if (release.sha256) payload.sha256 = release.sha256;
      if (sourceDecision) Object.assign(payload, sourceDecision);
      if (execution) { payload.target = execution.target; payload.sha256 = execution.expected_sha256; }
      try {
        const data = await api('POST', '/api/v1/sharing/install-remote', payload, 120_000);
        installedData = data;
        break;
      } catch (err) {
        if (err?.status === 428 && err?.code === 'execution_target_required' && !execution) {
          execution = await choosePackageExecution(err.details);
          if (!execution) { button.disabled = false; remoteInstallLabel(button, () => origText); return; }
          continue;
        }
        if (err?.code !== 'source_trust_required' || !err?.details?.source) throw err;
        button.classList.remove('installing-progress');
        button.style.removeProperty('--dl');
        remoteInstallLabel(button, translate => translate('sharing.source_decision_required', 'Source approval required'));
        const action = await requestSourceTrustDecision(err.details);
        if (action === 'cancel') {
          button.disabled = false;
          remoteInstallLabel(button, () => origText);
          return;
        }
        // Bind the retry to exactly the complete key and fingerprint shown in
        // trusted UI. A key change between requests receives a fresh prompt.
        sourceDecision = {
          source_action: action,
          source_pubkey: err.details.source.pubkey,
          source_fingerprint: err.details.source.fingerprint,
          source_candidate_sha256: err.details.candidate.sha256,
        };
        button.classList.add('installing-progress');
        button.style.setProperty('--dl', '0%');
        progressLabel('installing');
      }
    }
    const data = installedData;
    if (data.provider_installed === true && data.module_installed === false) {
      _installedProviderVersions.set(product.name, data.version);
      await fetchInstalledVersions();
      showToast(`${data.provider_id} ${data.version}`, 'success');
      document.dispatchEvent(new CustomEvent('mdx:open-development-environments'));
      return;
    }
    scheduleModuleIconRefresh(data.name, data.version, data.package_digest);
    showToast(`Installed ${data.name} v${data.version}`, 'success');
    button.classList.remove('installing-progress');
    button.style.removeProperty('--dl');
    remoteInstallLabel(button, translate => translate('sharing.installed', 'Installed'));

    await fetchInstalledVersions();
    await Promise.all([loadSharing(), loadApps()]);

    refreshRemoteInstalledState();
  } catch (err) {
    const message = formatFriendlyError(err?.name === 'AbortError'
      ? 'request timed out after 120 seconds'
      : err, t);
    showToast(`Install failed: ${message}`, 'error');
    button.disabled = false;
    button.classList.remove('installing-progress');
    button.style.removeProperty('--dl');
    remoteInstallLabel(button, () => origText);
  } finally {
    off();
    button.classList.remove('installing-progress');
    button.style.removeProperty('--dl');
    button.style.removeProperty('width');
    unbindText(button);
    _remoteInstalls.delete(product.name);
    refreshRemoteInstalledState();
  }
}

function setText(id, value) {
  const el = document.getElementById(id);
  if (el) el.textContent = value;
}


function formatSize(bytes) {
  if (!bytes) return '0 B';
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}
