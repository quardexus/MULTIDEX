

import { api, listen } from '../api.js';
import { showToast } from '../components/toast.js';
import { t } from '../i18n.js';
import { formatFriendlyError } from './friendly-errors.js';

const UPDATE_SERVER = 'https://update.quardexus.com';
const PLATFORM_RE   = /^(windows|linux|darwin)-(amd64|arm64)$/;

// A Multidex window is left open for weeks, so a check that ran only at startup
// would never see a release. Six hours notices one within a quarter of a day at
// four requests a day — below any release cadence, above nothing.
const UPDATE_CHECK_INTERVAL_MS = 6 * 60 * 60 * 1000;
// Installed packages update from their own separately signed installer, never
// from the portable executable: a macOS .app from its DMG, a Debian
// installation from its .deb (installed by the host with administrator approval).
const PACKAGE_INSTALLERS = { app: { platform: 'darwin-', extension: 'dmg' }, deb: { platform: 'linux-', extension: 'deb' } };

let _latestUpdate = null;
let _updating = false;
let _cancelling = false;
let _launching = false;
// The version already offered. A repeat check must not reopen a modal the user
// closed: the poll is background work and never interrupts what they are doing.
let _announcedVersion = null;
let _localVersion = null;
let _targetVersion = null;
let _progressEpoch = 0;
let _hiddenProgress = false;
function updateDismissLabel(downloading) {
  const button = document.getElementById('updateSkip');
  if (!button) return;
  const key = downloading ? 'modal.cancel' : 'update.later';
  if (button.dataset) button.dataset.i18n = key;
  button.textContent = t(key, downloading ? 'Cancel' : 'Later');
}

function dismissUpdate() {
  if (_modalMode === 'notes' || !_updating) return postponeUpdate();
  _hiddenProgress = true;
  hideUpdateModal();
}
let _statusRequest = 0;
let _lastProgress = '';
let _restartWatch = null;
let _watchArgs = null;
let _notesProduct = 'multidex';
let _modalMode = 'update';
let _notesView = null;
let _notesRequest = 0;
let _notesAbort = null;
let _notesOpener = null;



export function initUpdates() {
  const btn = document.getElementById('updateBtn');
  if (btn) btn.addEventListener('click', startUpdate);

  const close = document.getElementById('updateModalClose');
  if (close) close.addEventListener('click', dismissUpdate);

  const skip = document.getElementById('updateSkip');
  if (skip) skip.addEventListener('click', postponeUpdate);

  for (const id of ['sidebarVersionButton', 'aboutVersionButton']) {
    const opener = document.getElementById(id);
    opener?.addEventListener('click', () => { void showReleaseNotes(opener); });
  }
  document.addEventListener?.('mdx:lang-changed', renderNotesView);
  document.getElementById('updateModal')?.addEventListener('keydown', event => {
    if (_modalMode !== 'notes') return;
    if (event.key === 'Escape') { event.preventDefault(); void dismissUpdate(); }
    if (event.key === 'Tab') {
      const close = document.getElementById('updateModalClose');
      const notes = document.getElementById('updateNotes');
      if (event.shiftKey && document.activeElement === close) {
        event.preventDefault(); notes?.focus();
      } else if (!event.shiftKey && document.activeElement === notes) {
        event.preventDefault(); close?.focus();
      }
    }
  });

  // All windows share the host's verified updater, including ordinary browsers.
  listen('self_update', (e) => {
    _progressEpoch++;
    onSelfUpdate(e.payload || {});
  });
  listen('connected', () => { void syncUpdateStatus(); });
  void syncUpdateStatus();
}

async function syncUpdateStatus() {
  const epoch = _progressEpoch;
  const request = ++_statusRequest;
  try {
    const state = await api('GET', '/api/v1/update');
    if (request !== _statusRequest || epoch !== _progressEpoch || !state) return;
    if (!_updating && !_lastProgress && ['error', 'cancelled'].includes(state.stage)) return;
    if (state.stage === 'idle') {
      // Reconnect can miss the final launching event while the server exits.
      if (_targetVersion && state.current === _targetVersion && state.current !== _localVersion) {
        watchBrowserRestart(_targetVersion);
      }
      return;
    }
    onSelfUpdate(state);
  } catch (_) { /* Disconnection and older hosts must not break the shell. */ }
}

function stopRestartWatch() {
  if (_restartWatch) clearTimeout(_restartWatch.timer);
  _restartWatch = null;
}

function watchBrowserRestart(version) {
  if (typeof window.nativeRunUpdater === 'function' || !version || _restartWatch) return;
  const watch = { timer: null, deadline: Date.now() + 180_000 };
  _restartWatch = watch;
  const poll = async () => {
    try {
      const state = await api('GET', '/api/v1/version', null, 2500);
      if (_restartWatch !== watch) return;
      // The new process must be accepted by the rollback watchdog first.
      if (state?.version === version && state.update_accepted === true) {
        stopRestartWatch();
        window.location.reload();
        return;
      }
    } catch (_) { /* The listener is briefly absent during replacement. */ }
    if (_restartWatch !== watch) return;
    if (Date.now() >= watch.deadline) {
      onSelfUpdate({ stage: 'error', error: t('update.restart_timeout', 'Could not confirm the restart. Check the server and refresh this page.') });
      return;
    }
    watch.timer = setTimeout(poll, 1000);
  };
  void poll();
}

function setUpdateProgress(percent, label) {
  const box = document.getElementById('updateProgress');
  const fill = document.getElementById('updateProgressFill');
  const text = document.getElementById('updateProgressLabel');
  if (_modalMode !== 'notes') box?.classList.remove('hidden');
  if (fill) fill.style.width = `${Math.max(0, Math.min(100, percent))}%`;
  if (text) text.textContent = label;
}

function resetUpdateButton() {
  const btn = document.getElementById('updateBtn');
  const btnText = document.getElementById('updateBtnText');
  if (btn) { btn.disabled = false; btn.style.opacity = ''; }
  if (btnText) btnText.textContent = t('update.update', 'Update');
}

function resetUpdateProgress() {
  const box = document.getElementById('updateProgress');
  const fill = document.getElementById('updateProgressFill');
  const text = document.getElementById('updateProgressLabel');
  box?.classList.add('hidden');
  if (fill) fill.style.width = '0%';
  if (text) text.textContent = '0%';
}

function onSelfUpdate(p) {
  if (!['downloading', 'installing', 'launching', 'error', 'cancelled'].includes(p.stage)) return;
  const progress = JSON.stringify([p.stage, p.version, p.done, p.total, p.error]);
  if (progress === _lastProgress) return;
  _lastProgress = progress;
  if (p.stage === 'error' || p.stage === 'cancelled') _hiddenProgress = false;
  updateDismissLabel(p.stage === 'downloading');
  if (p.version) _targetVersion = p.version;
  if (p.stage !== 'error' && p.stage !== 'cancelled') {
    if (p.version) _announcedVersion = p.version;
    if (!_hiddenProgress) document.getElementById('updateModal')?.classList.remove('hidden');
    const message = document.getElementById('updateMessage');
    if (_modalMode !== 'notes' && message && p.version) message.textContent = `${t('update.new_version', 'New version available:')} v${p.version}`;
    const btn = document.getElementById('updateBtn');
    if (btn) btn.disabled = true;
  }
  switch (p.stage) {
    case 'downloading': {
      _updating = true;
      _cancelling = false;
      _launching = false;
      const pct = p.total > 0 ? Math.round((p.done / p.total) * 100) : 0;
      const mb = (n) => (n / 1048576).toFixed(1);
      setUpdateProgress(pct,
        `${t('update.downloading', 'Downloading update…')} ${pct}% (${mb(p.done || 0)} / ${mb(p.total || 0)} MB)`);
      break;
    }
    case 'installing':
      // The system package manager owns this step and asks for the
      // administrator password; it cannot be cancelled from here.
      _updating = true;
      _launching = true;
      setUpdateProgress(100, t('update.installing', 'Installing… confirm with the administrator password'));
      break;
    case 'launching':
      _updating = true;
      _launching = true;
      setUpdateProgress(100, t('update.launching', 'Restarting…'));
      showToast(t('update.closing', 'Update verified; preparing restart'), 'info');
      watchBrowserRestart(p.version || _targetVersion);
      break;
    case 'error':
      stopRestartWatch();
      _updating = false;
      _cancelling = false;
      _launching = false;
      resetUpdateProgress();
      showToast(`${t('update.error', 'Update error:')} ${formatFriendlyError(p.error, t)}`, 'error');
      resetUpdateButton();
      restoreUpdateOffer();
      break;
    case 'cancelled':
      stopRestartWatch();
      _targetVersion = null;
      _updating = false;
      _cancelling = false;
      _launching = false;
      resetUpdateProgress();
      resetUpdateButton();
      if (_modalMode !== 'notes') hideUpdateModal();
      restoreUpdateOffer();
      break;
  }
}



// startUpdateWatch checks now and keeps checking for as long as the window
// lives. Nothing here can interrupt the user: a failed check is swallowed and a
// version already offered is not offered again.
function restoreUpdateOffer() {
  // A window opened mid-download may not yet have fetched the manifest.
  if (!_latestUpdate && _watchArgs) void checkUpdatesInBackground(..._watchArgs);
}

export function startUpdateWatch(localVersion, product, platform, updatePackage = '') {
  _localVersion = localVersion;
  _notesProduct = product || 'multidex';
  const runtimePlatform = String(platform || '').trim().toLowerCase();
  if (!PLATFORM_RE.test(runtimePlatform)) return;
  // Package type comes from the host, never the browser's own OS. Unknown
  // package formats must not accidentally offer a portable executable.
  if (updatePackage !== '' && !PACKAGE_INSTALLERS[updatePackage]) return;
  _watchArgs = [localVersion, product, runtimePlatform, updatePackage];
  void checkUpdatesInBackground(..._watchArgs);
  setInterval(() => {
    void checkUpdatesInBackground(..._watchArgs);
  }, UPDATE_CHECK_INTERVAL_MS);
}

function hasUpdateManifest(data) {
  return data && data.version && data.url && data.product && data.platform &&
    data.filename && data.signature_version && data.signature && data.sha256 &&
    Number.isSafeInteger(data.size) && data.size > 0;
}

export async function checkUpdatesInBackground(localVersion, product, platform, updatePackage = '') {
  if (_updating) return; // an update is already downloading — leave it alone
  const installer = updatePackage === '' ? null : PACKAGE_INSTALLERS[updatePackage];
  if (updatePackage !== '' && !installer) return;
  try {
    const ver = localVersion || '0.0.0';
    const channel = product || 'multidex';
    const runtimePlatform = String(platform || '').trim().toLowerCase();
    if (!PLATFORM_RE.test(runtimePlatform)) return;
    if (installer && (channel !== 'multidex' || !runtimePlatform.startsWith(installer.platform))) return;
    const res = await fetch(`${UPDATE_SERVER}/${channel}/${runtimePlatform}/${ver}`, { cache: 'no-cache' });

    if (res.status === 204) return;
    if (!res.ok) return;

    const data = await res.json();
    if (_updating) return; // a different window may have started while fetching
    if (!hasUpdateManifest(data)) return;
    if (data.product !== channel || data.platform !== runtimePlatform || !isNewer(data.version, ver)) return;

    let selected = data;
    if (installer) {
      // The ordinary check selects the release, but an installed package needs
      // its separately signed installer (DMG with Info.plist, resources and
      // signature; .deb with its package metadata). Fetch the exact immutable
      // sidecar; a missing package is not permission to replace the installed
      // executable with the raw release instead.
      if (!/^[A-Za-z0-9._-]+$/.test(data.version)) return;
      const filename = `multidex-app_${data.version}_${runtimePlatform.replace('-', '_')}.${installer.extension}`;
      const url = `${UPDATE_SERVER}/${channel}/download/${data.version}/${filename}`;
      const response = await fetch(`${url}.update.json`, { cache: 'no-cache', redirect: 'error' });
      if (!response.ok) return;
      selected = await response.json();
      if (_updating || !hasUpdateManifest(selected)) return;
      if (selected.product !== channel || selected.platform !== runtimePlatform ||
          selected.version !== data.version || selected.filename !== filename || selected.url !== url ||
          selected.signature_version !== 'quardexus.update.v1' ||
          !/^[a-f0-9]{64}$/.test(selected.sha256) || typeof selected.signature !== 'string') return;
      // This is only artifact selection. The host verifies the release's
      // Ed25519 signature and the complete downloaded package before applying it.
    }

    _latestUpdate = {
      version: selected.version,
      notes: data.notes || '',
      manifest: {
        signature_version: selected.signature_version,
        product: selected.product,
        version: selected.version,
        platform: selected.platform,
        filename: selected.filename,
        url: selected.url,
        size: selected.size,
        sha256: selected.sha256,
        signature: selected.signature,
      },
    };

    if (_modalMode === 'notes') return;
    if (_announcedVersion === data.version) return;
    _announcedVersion = data.version;
    showUpdateModal(_latestUpdate);
  } catch (err) {
    console.warn('Update check failed:', err);
  }
}



function setModalMode(mode) {
  _modalMode = mode;
  const title = document.getElementById('updateModalTitle');
  const footer = document.getElementById('updateActions');
  const key = mode === 'notes' ? 'update.release_notes' : 'update.title';
  if (title) {
    title.setAttribute?.('data-i18n', key);
    title.textContent = t(key, mode === 'notes' ? 'Release notes' : 'Update Available');
  }
  // The release notes view shows half again as many lines as the update offer.
  const notes = document.getElementById('updateNotes');
  if (notes) notes.rows = mode === 'notes' ? 9 : 6;
  if (mode === 'notes') {
    footer?.classList.add('hidden');
    document.getElementById('updateProgress')?.classList.add('hidden');
  } else {
    footer?.classList.remove('hidden');
  }
}

function renderNotesView() {
  if (_modalMode !== 'notes' || !_notesView) return;
  const message = document.getElementById('updateMessage');
  const notes = document.getElementById('updateNotes');
  if (message) message.textContent = _notesView.version ? `v${_notesView.version}` : '—';
  if (notes) {
    notes.value = _notesView.state === 'loading'
      ? t('update.notes_loading', 'Loading release notes…')
      : _notesView.state === 'error'
        ? t('update.notes_error', 'Could not load release notes. Close and reopen this window to retry.')
        : _notesView.notes || t('update.no_notes', 'No release notes.');
    notes.setAttribute?.('aria-busy', String(_notesView.state === 'loading'));
  }
}

async function showReleaseNotes(opener) {
  const modal = document.getElementById('updateModal');
  if (!modal) return;
  const request = ++_notesRequest;
  _notesAbort?.abort();
  const controller = new AbortController();
  _notesAbort = controller;
  _notesOpener = opener;
  _notesView = { state: 'loading', version: _localVersion, notes: '' };
  setModalMode('notes');
  renderNotesView();
  modal.classList.remove('hidden');
  document.getElementById('updateModalClose')?.focus?.();
  const deadline = setTimeout(() => controller.abort(), 30_000);
  try {
    let version = _localVersion;
    let product = _notesProduct;
    // Version discovery is normally done during bootstrap. An early click must
    // still read the host's release, never the browser OS or the newest release.
    if (!version) {
      const host = await api('GET', '/api/v1/version', null, 10_000);
      version = host?.version;
      product = host?.update_product || 'multidex';
    }
    if (request !== _notesRequest) return;
    if (controller.signal.aborted) throw new Error('Release notes timed out');
    if (!parseSemver(version) || String(version).length > 128 || !/^[a-z0-9][a-z0-9._-]{0,79}$/i.test(product)) {
      throw new Error('Invalid release identity');
    }
    _notesView.version = version;
    renderNotesView();
    const response = await fetch(`${UPDATE_SERVER}/${encodeURIComponent(product)}/download/${encodeURIComponent(version)}/notes.md`, {
      signal: controller.signal, cache: 'force-cache', redirect: 'error',
    });
    if (!response.ok && response.status !== 404) throw new Error('Release notes unavailable');
    const notes = response.status === 404 ? '' : await response.text();
    if (request !== _notesRequest || _modalMode !== 'notes') return;
    if (controller.signal.aborted) throw new Error('Release notes timed out');
    _notesView.state = 'ready';
    _notesView.notes = notes;
    renderNotesView();
  } catch (_) {
    if (request !== _notesRequest || _modalMode !== 'notes') return;
    _notesView.state = 'error';
    renderNotesView();
  } finally {
    clearTimeout(deadline);
    if (_notesAbort === controller) _notesAbort = null;
  }
}

function showUpdateModal(info) {
  const el = document.getElementById('updateModal');
  if (!el || _modalMode === 'notes') return;
  setModalMode('update');

  const msg   = document.getElementById('updateMessage');
  const notes = document.getElementById('updateNotes');

  if (msg)   msg.textContent = `${t('update.new_version', 'New version available:')} v${info.version}`;
  if (notes) notes.value = info.notes || t('update.no_notes', 'No release notes.');

  el.classList.remove('hidden');
}

function hideUpdateModal() {
  const el = document.getElementById('updateModal');
  if (el) el.classList.add('hidden');
}

async function postponeUpdate() {
  // Closing release notes is never an updater cancellation, even when another
  // window started a download while the notes were being read.
  if (_modalMode === 'notes') {
    _notesRequest++;
    _notesAbort?.abort();
    _notesAbort = null;
    _notesView = null;
    setModalMode('update');
    if (_updating) {
      showUpdateModal(_latestUpdate || { version: _targetVersion, notes: '' });
      document.getElementById('updateProgress')?.classList.remove('hidden');
    } else if (_latestUpdate && _announcedVersion !== _latestUpdate.version) {
      _announcedVersion = _latestUpdate.version;
      showUpdateModal(_latestUpdate);
    } else {
      hideUpdateModal();
      _notesOpener?.focus?.();
    }
    _notesOpener = null;
    return;
  }
  const skip = document.getElementById('updateSkip');
  if (_updating) {
    if (_launching) {
      showToast(t('update.closing', 'Update verified; preparing restart'), 'info');
      return;
    }
    if (_cancelling) return;
    _cancelling = true;
    setUpdateProgress(0, t('update.cancelling', 'Cancelling…'));
    if (skip) skip.disabled = true;
    try {
      const err = typeof window.nativeCancelUpdater === 'function'
        ? await window.nativeCancelUpdater()
        : (await api('POST', '/api/v1/update/cancel'), '');
      if (err) {
        _cancelling = false;
        showToast(formatFriendlyError(err, t), 'error');
        return;
      }
      // Host cleanup is asynchronous. Stay active until the authoritative
      // terminal event arrives, so closing cannot strand a partial file.
    } catch (error) {
      _cancelling = false;
      showToast(`${t('update.error', 'Update error:')} ${formatFriendlyError(error, t)}`, 'error');
      return;
    } finally {
      if (skip) skip.disabled = false;
    }
  }
  if (!_updating) hideUpdateModal();
}



async function startUpdate() {
  if (_modalMode === 'notes' || !_latestUpdate || !_latestUpdate.manifest || _updating) return;

  const btn     = document.getElementById('updateBtn');
  const btnText = document.getElementById('updateBtnText');
  if (btn) { btn.disabled = true; btn.style.opacity = '0.6'; }
  if (btnText) btnText.textContent = t('update.updating', 'Updating...');
  _updating = true;
  _hiddenProgress = false;
  updateDismissLabel(true);
  _cancelling = false;
  _launching = false;

  try {
    _targetVersion = _latestUpdate.version;
    _lastProgress = '';
    _progressEpoch++; // invalidate a snapshot fetched before this action
    setUpdateProgress(0, t('update.downloading', 'Downloading update…'));
    // Both transports invoke the same signature/hash checks and host restart.
    // Set progress before awaiting: SSE may already report a later stage.
    const err = typeof window.nativeRunUpdater === 'function'
      ? await window.nativeRunUpdater(JSON.stringify(_latestUpdate.manifest))
      : (await api('POST', '/api/v1/update', _latestUpdate.manifest), '');
    if (err) throw new Error(err);
  } catch (e) {
    onSelfUpdate({ stage: 'error', error: e.message });
  }
}



// Mirrors compareVersions in internal/selfupdate/manifest.go — the Go side is
// the gate that actually applies the update, so the two must agree on what
// counts as newer. Build metadata is ignored; a prerelease ranks below the
// release it leads to, so 1.2.3-rc1 -> 1.2.3 is an upgrade.
const SEMVER_RE = /^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$/;

function parseSemver(v) {
  const m = SEMVER_RE.exec(String(v || '').trim());
  if (!m) return null;
  const pre = m[4] ? m[4].split('.') : [];
  if (pre.some(id => id === '')) return null;
  return { core: [Number(m[1]), Number(m[2]), Number(m[3])], pre };
}

function compareIdentifier(a, b) {
  const numA = /^\d+$/.test(a), numB = /^\d+$/.test(b);
  if (numA && numB) {
    const na = a.replace(/^0+/, ''), nb = b.replace(/^0+/, '');
    if (na.length !== nb.length) return na.length > nb.length ? 1 : -1;
    return na === nb ? 0 : (na > nb ? 1 : -1);
  }
  if (numA) return -1; // numeric identifiers rank below alphanumeric ones
  if (numB) return 1;
  return a === b ? 0 : (a > b ? 1 : -1);
}

function comparePrerelease(a, b) {
  if (!a.length || !b.length) {
    if (a.length === b.length) return 0;
    return a.length === 0 ? 1 : -1;
  }
  for (let i = 0; i < a.length && i < b.length; i++) {
    const c = compareIdentifier(a[i], b[i]);
    if (c !== 0) return c;
  }
  if (a.length === b.length) return 0;
  return a.length > b.length ? 1 : -1;
}

function isNewer(remote, local) {
  const r = parseSemver(remote), l = parseSemver(local || '0.0.0');
  if (!r || !l) return false; // an unparseable version is never an upgrade
  for (let i = 0; i < 3; i++) {
    if (r.core[i] !== l.core[i]) return r.core[i] > l.core[i];
  }
  return comparePrerelease(r.pre, l.pre) > 0;
}
