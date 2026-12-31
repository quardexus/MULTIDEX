
import { api, csrfHeaders, listen } from '../api.js';
import { savePackageResponse, getPackageSaveState, requestPackageSaveStatus, createPackageSaveFeedback } from './package-save.js';
import { currentAppContract } from '../app-contract.js';
import { appFrameSessionRetired, configureAppFrame, moduleFrameSource, retireAppFrameSession, revokeAppFrameSession, setAppFrameSource } from '../app-frame.js';
import { showToast } from '../components/toast.js';
import { reportDependencyError } from '../components/package-dependencies.js';
import { bindText, t, unbindText } from '../i18n.js';
import { currentSection, showSection } from '../router.js';
import { bindPublisherName, bindPublisherVerification } from './publisher-label.js';
import { esc, formatName } from '../util.js';
import { isModuleAPIReady, waitForModuleInStatus, waitForModuleStatus, waitForModuleStopped, MODULE_START_TIMEOUT_MS, MODULE_READY_TIMEOUT_MS, requestModuleStart, requestModuleStop, stopModuleAfterFailedStart } from './module-wait.js';
import { openConfigEditor } from './config-editor.js';
import {choosePackageExecution} from './module-execution.js';
import { confirmDialog } from './confirm-dialog.js';
import { setAppNavTarget, clearAppNav } from './app-nav.js';
import { executeAppDebugTool, getAppDebugBridgeRevision, installAppDebugProbe, prepareAppDebugProbe, readSameOriginDocument, rejectAppDebugPending, releaseAppDebugProbe, waitForAppDebugBridge } from './app-debug.js';
import { clearPending, effectiveState, getPending, hasPending, reconcilePending, setPending, setVerifyRunning } from './module-state.js';
import { forgetModuleIcon, moduleIconMarkup, retainModuleIcons, revalidateModuleIcon } from './icon-cache.js';
import { createBackgroundLane } from './background-lane.js';
import { staleOpenAppNames } from './app-tab-state.js';
import { createAppDocking } from './app-docking.js';
import { createModuleWindowHandoff } from './module-window-handoff.js';
import { initAppTransfer } from './app-transfer.js';
import { openAppPermissionsModal } from './app-permissions.js';
import { getModuleMetadata, moduleDisplayName, syncModuleMetadata } from './module-metadata.js';
import { currentModuleStatus, readModuleStatus } from './module-status.js';
import { pruneResultElement, pruneResultToast, renderPruneFailure, renderPruneMessage, renderPrunePreview } from './versions-prune.js';
import { fillTemplate, pruneRequestItems, reconcilePrune } from './versions-prune-model.js';
import { formatFriendlyError } from './friendly-errors.js';

const pendingUninstalls = new Set();
const confirmingUninstalls = new Set();
const iconRefreshFallbacks = new Map();
const recentIconRefreshes = new Map();
const versionActivations = new Map();
const ICON_REFRESH_FALLBACK_MS = 250;
const ICON_REFRESH_DEDUPE_MS = 2000;
let appsListReady = false;
let appsLoadGeneration = 0;
let lastAppGroups = [];
let versionsLoadGeneration = 0;
// "Delete old versions" (manual only): the one preview or deletion of the open
// Versions dialog, the last list it showed and the outcome shown above that
// list until the dialog closes.
let versionsPrune = null;
let versionsPruneOutcome = null;
let versionsListData = null;
let appAPILoadGeneration = 0;
let authorTrustResolve = null;
export function initAppsSection() {
  initAuthorTrustDialog();
  getModuleWindows();
  getAppTransfer();
  document.addEventListener('mdx:section-changed', () => { appTransfer?.cancel(); appTransfer?.refresh(); });
  document.addEventListener('mdx:lang-changed', () => appTransfer?.refresh());
  window.addEventListener('pagehide', event => {
    appTransfer?.cancel();
    appDocking?.cancel();
    if (!event.persisted) {
      appFramesDisposed = true;
      missingFrameRequests.clear();
      appTransfer?.dispose(); appTransfer = null;
      appDocking?.destroy(); appDocking = null;
    }
  });
  window.addEventListener('pageshow', () => { appDocking?.render(); appTransfer?.refresh(); });
  document.addEventListener('mdx:lang-changed', renderAppTabs);
  listen('module_status_changed', (event) => {
    const { name, status, start_time: startTime } = event.payload || {};
    const request = missingFrameRequests.get(name);
    if (request && startTime) {
      request.observedEpoch = startTime;
      request.epochRevision = (request.epochRevision || 0) + 1;
    }
    if (status === 'uninstalled') {
      clearPending(name);
      pendingUninstalls.delete(name);
    }
    // A delayed event from the previous process must not replace the identity
    // already observed in /status. Reconcile an ambiguous event from the host.
    const entry = openApps.get(name);
    if (startTime && entry?.startTime && !sameAppProcessEpoch(entry.startTime, startTime)) {
      void refreshAppsState().catch(() => {});
      return;
    }
    closeAppViewIfStopped(name, status);
    if (status === 'running') {
      syncOpenAppFrameMetadata(event.payload);
      // An admitted frame-tool call explicitly requests readiness now. Ordinary
      // status events remain observations and never mount a missing document.
      if (event.payload?.frame_requested === true && typeof name === 'string' && /^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(name) && !appFramesDisposed) {
        openApps.get(name)?.lane?.skip();
        if (!openApps.has(name) && !missingFrameRequests.has(name)) void recoverMissingAppFrame(name);
      }
    }
  });
  listen('module_uninstalled', (event) => {
    const name = event.payload?.name;
    forgetModuleIcon(name);
    clearPending(name);
    pendingUninstalls.delete(name);
    closeAppViewIfStopped(name, 'uninstalled');
  });
  listen('module_installed', (event) => {
    const name = event.payload?.name;
    if (!name) return;
    missingFrameRequests.delete(name);
    // Keep painting the prior verified bytes while a same-version rebuild is
    // read and hashed. Visible copies swap only when icon.svg really changed.
    void refreshModuleIcon(name, event.payload?.version, event.payload?.package_digest);
    reloadAppView(name);
    refreshOpenVersions(name);
  });
  listen('module_version_deleted', ({ payload }) => refreshOpenVersions(payload?.name));
  // Before every call to a frame tool the host asks the shell to reconcile
  // the running module. The existing frame is reused, so wake it: a hidden
  // frame whose credential lapsed never sees the calls the host refuses.
  listen('module_status_changed', ({ payload }) => {
    if (payload?.status === 'running' && payload.name) wakeAppFrame(payload.name);
  });
  // A call has waited for this module's frame and no window has a ready one:
  // a background frame is replaced. A tab the user is looking at is reloaded
  // only when its session is already dead (every request it makes fails);
  // otherwise it gets the same wake.
  listen('module_frame_reload', ({ payload }) => {
    const name = payload?.name;
    if (typeof name !== 'string' || !/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(name) || appFramesDisposed || missingFrameRequests.has(name)) return;
    const entry = openApps.get(name);
    if (!entry) { void recoverMissingAppFrame(name); return; }
    if (entry.replaceLoad) return;   // its new page is still loading
    entry.lane?.skip();
    if (entry.background || appFrameSessionRetired(payload.name)) reloadAppView(payload.name);
    else wakeAppFrame(payload.name);
  });
  // Another window's frame took this module. A frame here minted before it
  // freezes until the user takes the module back. A mint still in flight in
  // this window is awaited first: a window never freezes for its own frame.
  listen('module_frame_taken', ({ payload }) => {
    const name = payload?.name, session = payload?.session, minted = Number(payload?.minted);
    if (!name || typeof session !== 'string' || !Number.isFinite(minted)) return;
    const decide = () => {
      const entry = openApps.get(name);
      if (entry && !entry.closed && entry.frameSession && entry.frameSession !== session &&
          minted > (entry.frameMinted || 0)) freezeAppFrame(entry);
    };
    const pending = appLaunchTails.get(name);
    if (pending) pending.then(decide, decide);
    else decide();
  });
  // Archive events are not replayed after reconnect, and an inactive release
  // can disappear without changing the active package's status metadata.
  listen('connected', () => refreshOpenVersions(document.getElementById('versionsModal')?.dataset.name));
  // End of the startup signature pass: pseudo-starting autostart cards hand
  // over to their real statuses.
  listen('startup_verify', (event) => {
    setVerifyRunning(!!event.payload?.running, event.payload?.autostart);
  });

  document.getElementById('btn-back-to-apps')?.addEventListener('click', () => closeAppView());
  document.getElementById('versionsModalClose')?.addEventListener('click', closeVersionsModal);
  document.getElementById('versionsModal')?.addEventListener('click', (event) => {
    if (event.target.id === 'versionsModal') closeVersionsModal();
  });
  document.getElementById('versionsPruneOpen')?.addEventListener('click', () => {
    const name = document.getElementById('versionsModal')?.dataset.name;
    if (name) void startVersionsPrune(name);
  });
  document.getElementById('versionsPruneCancel')?.addEventListener('click', cancelVersionsPrune);
  document.getElementById('versionsPruneConfirm')?.addEventListener('click', () => void confirmVersionsPrune());
  document.addEventListener('keydown', (event) => {
    // Escape only ever cancels the preview; it never confirms a deletion.
    if (event.key !== 'Escape' || !['loading', 'preview'].includes(versionsPrune?.stage)) return;
    if (document.getElementById('versionsModal')?.classList.contains('hidden')) return;
    event.preventDefault();
    cancelVersionsPrune();
  });
  document.getElementById('appAPIModalClose')?.addEventListener('click', closeAppAPIModal);
  document.getElementById('appAPIModal')?.addEventListener('click', (event) => {
    if (event.target.id === 'appAPIModal') closeAppAPIModal();
  });


  const installBtn = document.getElementById('btn-install-dex');
  const fileInput  = document.getElementById('dex-file-input');
  installBtn?.addEventListener('click', () => {
    armPickerNotice(fileInput);
    fileInput?.click();
  });
  fileInput?.addEventListener('cancel', clearPickerNotice);
  fileInput?.addEventListener('change', () => {
    const files = Array.from(fileInput.files || []);
    // Released right away, not when the installs finish: the same package must be
    // pickable again, and the picker has to reopen while one is still installing.
    fileInput.value = '';
    // The queue takes the button over BEFORE the notice lets go of it, so the
    // spinner that started when the dialog closed never resets in between.
    if (files.length > 0) enqueueInstalls(files);
    clearPickerNotice();
  });
}

function settleAuthorTrustDialog(decision) {
  document.getElementById('authorTrustModal')?.classList.add('hidden');
  const resolve = authorTrustResolve;
  authorTrustResolve = null;
  resolve?.(decision);
}

function initAuthorTrustDialog() {
  const modal = document.getElementById('authorTrustModal');
  if (!modal || modal.dataset.ready === '1') return;
  modal.dataset.ready = '1';
  document.getElementById('authorTrustCancel')?.addEventListener('click', () => settleAuthorTrustDialog('cancel'));
  document.getElementById('authorTrustClose')?.addEventListener('click', () => settleAuthorTrustDialog('cancel'));
  document.getElementById('authorTrustAllow')?.addEventListener('click', () => settleAuthorTrustDialog('trust_and_install'));
  modal.addEventListener('click', event => {
    if (event.target === modal) settleAuthorTrustDialog('cancel');
  });
  document.addEventListener('keydown', event => {
    if (event.key === 'Escape' && !modal.classList.contains('hidden')) {
      event.preventDefault();
      settleAuthorTrustDialog('cancel');
    }
  });
}

function requestAuthorTrustDecision(details, fileName) {
  const author = details?.author;
  if (!author?.pubkey || !author?.fingerprint) return Promise.resolve('cancel');
  if (authorTrustResolve) settleAuthorTrustDialog('cancel');
  const modal = document.getElementById('authorTrustModal');
  if (!modal) return Promise.resolve('cancel');
  const packageLabel = document.getElementById('authorTrustPackage');
  const authorName = document.getElementById('authorTrustName');
  const fingerprint = document.getElementById('authorTrustFingerprint');
  if (packageLabel) packageLabel.textContent = fileName || '—';
  // An attested publisher reads "@name".
  bindPublisherName(authorName, { account: author.account, name: author.name });
  bindPublisherVerification(document.getElementById('authorTrustIdentityNote'), { account: author.account, signatureVerified: true });
  if (fingerprint) fingerprint.textContent = author.fingerprint;
  modal.classList.remove('hidden');
  setTimeout(() => document.getElementById('authorTrustCancel')?.focus(), 0);
  return new Promise(resolve => { authorTrustResolve = resolve; });
}

// The picker is a native modal window, and the page learns a package was chosen
// only once the browser has read its metadata — off a network share that read
// alone takes seconds, so hanging the first message on the change event makes
// the click look ignored for as long as it lasts. Closing the dialog hands the
// window its focus back before that read completes, which is the earliest moment
// the page can say anything at all; the notice is then replaced by real install
// progress, or dropped when the picker reports that nothing was chosen.
let pickerNoticeFocus = null;
let pickerNoticeDismiss = null;
let pickerNoticeDelay = 0;
let pickerNoticeTimer = 0;
let pickerNoticeHoldsButton = false;

function armPickerNotice(fileInput) {
  clearPickerNotice();
  // A runtime that reports cancels needs no fallback: every dialog ends in one
  // event or the other. Without it, an abandoned notice is bounded instead.
  const reportsCancel = !!fileInput && 'oncancel' in fileInput;
  pickerNoticeFocus = () => {
    // Focus returning only hints that the dialog closed. A dialog dismissed
    // within a blink delivers its cancel event a beat after the focus edge, and
    // announcing on the edge itself flashed the button busy for that beat. The
    // announcement waits the beat out — against a network read measured in
    // seconds, it is invisible.
    if (pickerNoticeDelay) return;
    pickerNoticeDelay = setTimeout(() => {
      pickerNoticeDelay = 0;
      pickerNoticeDismiss = showToast('Reading the package...', 'info', { sticky: true });
      // The button leaves its resting label too. While the worker is already
      // running it keeps the worker's own label — that one already reads
      // Installing — and the change event will bump its count.
      if (!installWorkerRunning) {
        setButtonBusy(document.getElementById('btn-install-dex'), true, 'Installing...', { keepClickable: true });
        pickerNoticeHoldsButton = true;
      }
      if (!reportsCancel) pickerNoticeTimer = setTimeout(clearPickerNotice, 8000);
    }, 200);
  };
  window.addEventListener('focus', pickerNoticeFocus);
}

function clearPickerNotice() {
  if (pickerNoticeFocus) {
    window.removeEventListener('focus', pickerNoticeFocus);
    pickerNoticeFocus = null;
  }
  if (pickerNoticeDelay) {
    clearTimeout(pickerNoticeDelay);
    pickerNoticeDelay = 0;
  }
  if (pickerNoticeTimer) {
    clearTimeout(pickerNoticeTimer);
    pickerNoticeTimer = 0;
  }
  if (pickerNoticeHoldsButton) {
    pickerNoticeHoldsButton = false;
    // An abandoned dialog puts the resting label back; a chosen package never
    // shows it — enqueueInstalls takes the button over in the same tick.
    if (!installWorkerRunning) setButtonBusy(document.getElementById('btn-install-dex'), false);
  }
  pickerNoticeDismiss?.(true);
  pickerNoticeDismiss = null;
}

// The queue is the source of truth and the file dialog only ever appends to it.
// One worker drains it, strictly one package in flight — each install registers
// a module and restarts it — and it walks every package through the same steps
// the old synchronous flow did, so the interface is held correct at each point:
// the count on the button (which stays clickable so the dialog can keep topping
// the queue up), one notice per package, the grid refreshed before the next
// package starts.
const installQueue = [];
let installWorkerRunning = false;

function enqueueInstalls(files) {
  installQueue.push(...files);
  updateInstallButton();
  if (!installWorkerRunning) runInstallWorker();
}

function updateInstallButton() {
  const installBtn = document.getElementById('btn-install-dex');
  const queued = installQueue.length;
  const label = queued > 0 ? `Installing... (${queued} queued)` : 'Installing...';
  setButtonBusy(installBtn, true, label, { keepClickable: true });
}

async function runInstallWorker() {
  installWorkerRunning = true;
  let installed = 0;
  let failed = 0, cancelled = 0;

  try {
    while (installQueue.length > 0) {
      const file = installQueue.shift();
      updateInstallButton();
      const result = await installOnePackage(file);
      if (result === true) installed++;
      else if (result === null) cancelled++;
      else failed++;
    }
  } finally {
    // Whatever happens, the worker must be able to run again and the control
    // must come back to its own label.
    installWorkerRunning = false;
    setButtonBusy(document.getElementById('btn-install-dex'), false);
  }

  if (installed + failed + cancelled > 1 && installed + failed > 0) {
    const total = installed + failed;
    const summary = failed > 0
      ? `Done: ${installed}/${total} installed, ${failed}/${total} failed`
      : `All ${total} packages installed`;
    showToast(cancelled ? summary + ' · ' + t('modal.cancel', 'Cancel') + ': ' + cancelled : summary, failed > 0 ? 'warning' : 'success');
  }
  setTimeout(refreshAppsState, 600);
}

// One package start to finish: the request, the module showing up in the status
// list, the grid repaint, the outcome notice, the permissions review — each step
// awaited before the worker takes the next file. Nothing runs behind the queue's
// back, so nothing can race it.
async function uploadDexPackage(file, execution = null, providerOnly = false, expectedProviderVersion = '') {
  const form = new FormData();
  form.append('package', file);
	if (expectedProviderVersion) form.append('expected_provider_version', expectedProviderVersion);
  if (execution) { form.append('target', execution.target); form.append('expected_sha256', execution.expected_sha256); }
  const resp = await fetch(providerOnly ? '/api/v1/development/stacks/providers/import' : '/api/v1/modules/install', { method: 'POST', headers: csrfHeaders(), body: form });
  const data = resp.ok ? await resp.json() : await resp.json().catch(() => ({}));
  if (!resp.ok) {
    const error = new Error(data.error || `HTTP ${resp.status}`);
    error.status = resp.status;
    error.code = data.code || '';
    error.details = data;
    throw error;
  }
  return data;
}

export function installStackProvider(file) { return installOnePackage(file, true); }

async function installOnePackage(file, providerOnly = false) {
  let installingName = '';
  const dismissInstalling = showToast(`Installing ${file.name}...`, 'info', { sticky: true });
  try {
    let data;
    let execution = null, authorApproved = false, expectedProviderVersion = '';
    for (;;) { try {
      data = await uploadDexPackage(file, execution, providerOnly, expectedProviderVersion);
      break;
    } catch (error) {
	  if (error?.status === 428 && error?.code === 'provider_update_required' && !expectedProviderVersion) {
		if (!await confirmDialog({title:t('development.update_provider','Update stack provider'), message:`${error.details.provider_id}: ${error.details.current_version} → ${error.details.version}`, confirmLabel:t('update.update','Update'), cancelLabel:t('modal.cancel','Cancel'), destructive:false, icon:'update'})) { dismissInstalling(true); return null; }
		expectedProviderVersion = error.details.current_version; continue;
	  }
      if (error?.status === 428 && error?.code === 'execution_target_required' && !execution) {
        execution = await choosePackageExecution(error.details);
        if (!execution) { dismissInstalling(true); return null; }
        continue;
      }
      if (error?.status !== 428 || error?.code !== 'author_trust_required') throw error;
      if (authorApproved) throw error;
      const decision = await requestAuthorTrustDecision(error.details, file.name);
      if (decision !== 'trust_and_install') {
        dismissInstalling(true);
        showToast(`${t('modal.cancel', 'Cancel')}: ${file.name}`, 'info');
        return null;
      }
      const author = error.details?.author;
      const trusted = await api('POST', '/api/v1/p2p/authors', {
        name: author?.name || '',
        pubkey: author?.pubkey || '',
        attestation: author?.attestation || '',
      });
      if (trusted?.fingerprint !== author?.fingerprint) {
        throw new Error('trusted author identity did not match the verified package');
      }
      authorApproved = true;
    } }
	if (data.provider_operation) {
	  document.dispatchEvent(new CustomEvent('mdx:open-development-environments'));
	  let operation = data.provider_operation;
	  const deadline = Date.now() + 10 * 60 * 1000;
	  while (['queued','running','cancelling'].includes(operation.state) && Date.now() < deadline) {
		await new Promise(resolve => setTimeout(resolve, 1200));
		operation = await api('GET', `/api/v1/development/stacks/operations/${encodeURIComponent(operation.id)}`);
	  }
	  if (operation.state !== 'completed') throw new Error(operation.error?.message || t('development.unknown_outcome','Outcome unknown. Refresh to check the original request.'));
	  dismissInstalling(true); showToast(`${data.provider_id} ${data.version}`, 'success'); return true;
	}
    installingName = data.name;
    scheduleModuleIconRefresh(data.name, data.version, data.package_digest);
    setPending(installingName, 'installing');
    await waitForModuleInStatus(data.name, 8000);
    dismissInstalling(true);
    clearPending(installingName);
    await refreshAppsState();
    showToast(`Installed ${data.name} v${data.version}`, 'success');
    if (data.restart_error) {
      showToast(`Installed ${data.name}, but restart failed - ${data.restart_error}`, 'error');
    }
    if ((data.permission_diff || []).some(change => change.change === 'added')) {
      showToast(`Review ${data.permission_width || 1} requested neighboring-app permission set(s).`, 'warning');
      await openAppPermissionsModal(data.name);
    }
    return true;
  } catch (e) {
    dismissInstalling(true);
    if (installingName) clearPending(installingName);
    showToast(`Failed ${file.name} - ${formatFriendlyError(e, t)}`, 'error');
    return false;
  }
}

export async function loadApps(snapshot = null) {
  const generation = ++appsLoadGeneration;
  showAppsLoadingState();
  try {
    const statusRequest = snapshot?.status
      ? Promise.resolve(snapshot.status)
      : readModuleStatus();
    // Start the independent request in parallel, but handle its rejection now:
    // status can take longer, and a rejected promise left bare until the later
    // await would otherwise be reported as unhandled.
    const groupRequest = (
      snapshot?.groups
        ? Promise.resolve(snapshot.groups)
        : api('GET', '/api/v1/module-groups')
    ).then(
      groupData => ({ groupData }),
      error => ({ error }),
    );
    let data = currentModuleStatus(await statusRequest);
    if (generation !== appsLoadGeneration) return;
    let mods = applyModuleStatus(data);
    // Group metadata only affects Library layout. Do not let it delay or veto
    // the authoritative status repair above.
    const { groupData, error: groupError } = await groupRequest;
    if (generation !== appsLoadGeneration) return;
    const current = currentModuleStatus(data);
    if (current !== data) {
      data = current;
      mods = applyModuleStatus(data);
    }
    // A group service failure must not leave old app names, versions or types
    // in otherwise healthy status views. Keep the last known layout for now.
    if (groupError) console.warn('Module groups refresh failed:', groupError);
    if (groupData) lastAppGroups = Array.isArray(groupData.groups) ? groupData.groups : [];
    const groups = lastAppGroups;
    renderAppsGrid(mods, groups, 'apps-grid');
    renderAppsListGrid(mods, groups, 'apps-list');
    showAppsReadyState();
  } catch (e) {
    if (generation !== appsLoadGeneration) return;
    console.error('loadApps error:', e);
    showAppsLoadError(e);
  }
}

function applyModuleStatus(data) {
  // A window opened mid-verification learns the pass state from the status
  // payload; the startup_verify event ends it live.
  setVerifyRunning(!!(data.verify && data.verify.running), data.verify?.autostart);
  const mods = Array.isArray(data.modules) ? data.modules : Object.values(data.modules || {});
  const metadataChanges = syncModuleMetadata(mods);
  for (const module of mods) syncOpenAppPresentation(module);
  retainModuleIcons(mods.map(module => module.name));
  reconcilePending(mods);
  // Events are a low-latency nudge, not durable state. A reconnect has no
  // replay, and the bounded fan-out queue may discard an older transition.
  // Repair the tab/iframe registry from every accepted status snapshot so a
  // stopped, crashed, failed or uninstalled app can never remain interactive.
  reconcileOpenAppTabs(mods);
  // Started modules keep live background frames (frame tools callable, the
  // launch verification already paid) whether or not anyone opened a tab.
  syncBackgroundAppFrames(mods);
  renderAppTabs();
  refreshOpenAppMetadata(metadataChanges);
  return mods;
}

function showAppsLoadingState() {
  if (appsListReady) return;
  document.getElementById('apps-loading-state')?.classList.remove('hidden');
  document.getElementById('apps-load-error')?.classList.add('hidden');
  document.getElementById('apps-list')?.classList.add('hidden');
  document.getElementById('apps-empty')?.classList.add('hidden');
}

function showAppsReadyState() {
  appsListReady = true;
  document.getElementById('apps-loading-state')?.classList.add('hidden');
  document.getElementById('apps-load-error')?.classList.add('hidden');
  document.getElementById('apps-list')?.classList.remove('hidden');
}

function showAppsLoadError(error) {
  document.getElementById('apps-loading-state')?.classList.add('hidden');
  if (appsListReady) return;
  document.getElementById('apps-list')?.classList.add('hidden');
  document.getElementById('apps-empty')?.classList.add('hidden');
  const errorPanel = document.getElementById('apps-load-error');
  const message = document.getElementById('apps-load-error-message');
  if (message) message.textContent = error?.message || String(error || 'Unknown error');
  errorPanel?.classList.remove('hidden');
}

function renderAppsGrid(modules, groups, containerId) {
  const grid = document.getElementById(containerId);
  if (!grid) return;

  const running = modules.filter(m => ['running', 'starting'].includes(effectiveState(m)));
  if (!running.length) {
    grid.classList.remove('module-groups-host');
    grid.innerHTML = `<div style="color:var(--muted);font-family:Rajdhani,sans-serif;font-size:13px">${t('modules.none_running', 'No running modules')}</div>`;
    return;
  }

  renderGroupedCards(grid, running, groups, m => `
    <div class="app-card" data-name="${esc(m.name)}" data-port="${m.port}">
      <div class="app-card-icon">${getModuleIcon(m.name, m.version)}</div>
      <div class="app-card-name">${esc(moduleDisplayName(m))}</div>
      <div class="app-card-port">${effectiveState(m) === 'starting' ? t('apps.state_starting', 'Starting...') : m.port ? ':' + m.port : 'web'}</div>
    </div>`);

  grid.querySelectorAll('.app-card').forEach(card => {
    const module = running.find(item => item.name === card.dataset.name);
    if (!module?.frontend) {
      card.classList.add('app-card--noninteractive');
      return;
    }
    card.setAttribute('tabindex', '0');
    card.setAttribute('role', 'button');
    card.setAttribute('aria-label', moduleDisplayName(module));
    const openCard = () => {
      // Opening can fail (capability mint, signature verification): show it
      // instead of losing it to an unhandled rejection.
      openAppView(card.dataset.name, parseInt(card.dataset.port), module)
        .catch(reportAppOpenError);
    };
    card.addEventListener('click', openCard);
    card.addEventListener('keydown', (e) => {
      if (e.target === card && (e.key === 'Enter' || e.key === ' ')) {
        e.preventDefault();
        openCard();
      }
    });
  });
}

function renderAppsListGrid(modules, groups, containerId) {
  const grid = document.getElementById(containerId);
  const empty = document.getElementById('apps-empty');
  if (!grid) return;

  const visibleModules = modules.filter(m => getPending(m.name) !== 'installing');
  if (!visibleModules.length) {
    grid.classList.remove('module-groups-host');
    grid.innerHTML = '';
    empty?.classList.remove('hidden');
    return;
  }
  empty?.classList.add('hidden');

  renderGroupedCards(grid, visibleModules, groups, m => {
    // The same unified resolver the engine table renders from: an autostart
    // module during the startup pass is already "starting" here too, so the
    // two surfaces can never disagree.
    const state = effectiveState(m);
    const isDeleting = state === 'deleting';
    const isStarting = state === 'starting';
    const isBusy = isDeleting || isStarting || state === 'stopping' || state === 'installing';
    const isRunning = state === 'running';
    const isStopping = state === 'stopping';
    const statusClass = isRunning ? 'app-card--running' : 'app-card--stopped';
    const busyClass = isBusy ? `app-card--busy ${isDeleting ? 'app-card--deleting' : ''} ${isStarting && m.frontend ? 'app-card--openable' : ''}` : '';
    const statusLabel = (isStarting ? t('apps.state_starting', 'Starting...') : isStopping ? t('apps.state_stopping', 'Stopping...') : isDeleting ? t('apps.state_removing', 'Removing...') : (isRunning ? t('apps.state_running', 'Running') : t('apps.state_stopped', 'Stopped')))
      + (m.port ? ` - :${m.port}` : '');
    // One lifecycle slot: Start until the module runs, then a red Stop. During
    // a transition its button stays in place, dimmed and disabled, until the
    // backend reports the new state.
    // Each label also reserves the other one's width, so Start and Stop are
    // the same size in every language and the card does not shift between them.
    const startLabel = t('apps.start', 'Start'), stopLabel = t('apps.stop', 'Stop');
    const lifecycleLabel = (label, other) =>
      `<span class="app-card-lifecycle-label"><span>${label}</span><span aria-hidden="true">${other}</span></span>`;
    const lifecycleButton = (isRunning || isStopping)
      ? `<button class="btn btn--sm btn--danger app-card-stop" title="${stopLabel}" ${isStopping ? 'disabled' : ''}>${lifecycleLabel(stopLabel, startLabel)}</button>`
      : `<button class="btn btn--sm btn--success app-card-start" title="${startLabel}" ${isBusy ? 'disabled' : ''}>${lifecycleLabel(startLabel, stopLabel)}</button>`;
    // The gear contour spans y=2.4..22.6: centre that ink in its unchanged 12px
    // SVG viewport. The trash extends 1 CSS px upward; its bottom stays fixed.
    return `
    <div class="app-card-large ${statusClass} ${busyClass}" data-name="${esc(m.name)}" data-port="${m.port || 0}" data-frontend="${m.frontend ? 'true' : 'false'}">
      <div class="app-card-icon">${getModuleIcon(m.name, m.version)}</div>
      <div class="app-card-info">
        <div class="app-card-name">${esc(moduleDisplayName(m))}</div>
        <div class="app-card-meta app-card-meta--compact">
          <span class="app-card-details">
            <span class="module-type-badge module-type-badge--${esc(m.type || 'app')}"><span class="module-type-badge-label">${esc(moduleTypeTitle(m.type))}</span></span>
            <span class="dot dot--${isRunning ? 'green' : 'gray'}"></span>
            <span class="app-card-status" title="${esc(statusLabel)}">${esc(statusLabel)}</span>
          </span>
          <span class="app-card-version">v${esc(m.version || '?')}</span>
        </div>
      </div>
      <div class="app-card-actions">
        ${lifecycleButton}
        <button class="btn btn--sm app-card-config" title="${t('cfg.title', 'Config')}" ${isBusy ? 'disabled' : ''}>
          <svg viewBox="0 0.5 24 24" fill="currentColor" width="12" height="12"><path d="M19.14 12.94c.04-.3.06-.61.06-.94s-.02-.64-.07-.94l2.03-1.58a.49.49 0 0 0 .12-.61l-1.92-3.32a.49.49 0 0 0-.59-.22l-2.39.96a7.02 7.02 0 0 0-1.62-.94l-.36-2.54a.484.484 0 0 0-.48-.41h-3.84c-.24 0-.43.17-.47.41l-.36 2.54c-.59.24-1.13.57-1.62.94l-2.39-.96a.47.47 0 0 0-.59.22L2.74 9.87a.48.48 0 0 0 .12.61l2.03 1.58c-.05.3-.07.62-.07.94s.02.64.07.94l-2.03 1.58a.49.49 0 0 0-.12.61l1.92 3.32c.12.22.37.29.59.22l2.39-.96c.5.37 1.04.7 1.62.94l.36 2.54c.05.24.24.41.48.41h3.84c.24 0 .44-.17.47-.41l.36-2.54c.59-.24 1.13-.57 1.62-.94l2.39.96c.22.08.47 0 .59-.22l1.92-3.32a.47.47 0 0 0-.12-.61l-2.01-1.58zM12 15.6c-1.98 0-3.6-1.62-3.6-3.6s1.62-3.6 3.6-3.6 3.6 1.62 3.6 3.6-1.62 3.6-3.6 3.6z"/></svg>
        </button>
        <button class="btn btn--sm btn--danger app-card-remove" title="${t('apps.uninstall', 'Uninstall')}" ${isBusy ? 'disabled' : ''}>
          <svg viewBox="0 0 24 24" fill="currentColor" width="12" height="12"><path d="M6 19c0 1.1.9 2 2 2h8c1.1 0 2-.9 2-2V5H6v14zm3.46-7.12l1.41-1.41L12 11.59l1.12-1.12 1.41 1.41L13.41 13l1.12 1.12-1.41 1.41L12 14.41l-1.12 1.12-1.41-1.41L10.59 13l-1.13-1.12zM15.5 2l-1-1h-5l-1 1H5v2h14V2z"/></svg>
        </button>
      </div>
    </div>`;
  });

  grid.querySelectorAll('.app-card-large').forEach(card => {
    const isRunning = card.classList.contains('app-card--running');
    const module = visibleModules.find(item => item.name === card.dataset.name);
    if ((isRunning || effectiveState(module) === 'starting') && card.dataset.frontend === 'true') {
      card.style.cursor = 'pointer';
      card.setAttribute('tabindex', '0');
      card.setAttribute('role', 'button');
      card.setAttribute('aria-label', moduleDisplayName(module));
      const openCard = () => {
        openAppView(card.dataset.name, parseInt(card.dataset.port), module)
          .catch(reportAppOpenError);
      };
      card.addEventListener('click', openCard);
      card.addEventListener('keydown', (e) => {
        if (e.target === card && (e.key === 'Enter' || e.key === ' ')) {
          e.preventDefault();
          openCard();
        }
      });
    }
    // Start and Stop share one slot, so a quick transition can swap them under
    // the pointer: the second click of a double-click must not run the
    // opposite action.
    card.querySelector('.app-card-start')?.addEventListener('click', (e) => {
      e.stopPropagation();
      if (e.detail > 1) return;
      startApp(card.dataset.name, card);
    });
    card.querySelector('.app-card-stop')?.addEventListener('click', (e) => {
      e.stopPropagation();
      if (e.detail > 1) return;
      stopApp(card.dataset.name, card);
    });
    card.querySelector('.app-card-config')?.addEventListener('click', (e) => {
      e.stopPropagation();
      openConfigEditor(card.dataset.name);
    });
    card.querySelector('.app-card-remove')?.addEventListener('click', (e) => {
      e.stopPropagation();
      uninstallApp(card.dataset.name, card);
    });
  });
}

// groupModuleEntries buckets entries into their resolved presentation groups,
// in group order, dropping empty ones. Shared by the Modules grids and the
// Sharing panel so one tool is never presented as an application in one place
// and as a tool in another. Entries without a group_id (a peer's catalog knows
// only the kind) fall back to the system group for their type.
export function groupModuleEntries(entries, groups) {
  const definitions = normalizedGroups(groups);
  const known = new Map(definitions.map(group => [group.id, group]));
  const buckets = new Map(definitions.map(group => [group.id, []]));
  (entries || []).forEach(entry => {
    const fallback = defaultGroupForType(entry.type);
    const groupId = known.has(entry.group_id) ? entry.group_id : fallback;
    if (!buckets.has(groupId)) buckets.set(groupId, []);
    buckets.get(groupId).push(entry);
  });
  return definitions
    .map(group => ({ group, title: moduleGroupTitle(group), entries: buckets.get(group.id) || [] }))
    .filter(section => section.entries.length > 0);
}

function renderGroupedCards(host, modules, groups, renderCard) {
  const sections = groupModuleEntries(modules, groups)
    .map(section => ({ group: section.group, modules: section.entries }));

  host.classList.add('module-groups-host');
  host.innerHTML = sections.map(({ group, modules: entries }) => `
    <section class="module-group" data-group="${esc(group.id)}">
      <div class="module-group-heading">
        <span>${esc(moduleGroupTitle(group))}</span>
        <span class="module-group-count">${entries.length}</span>
      </div>
      <div class="apps-grid ${host.classList.contains('apps-grid--large') ? 'apps-grid--large' : ''} module-group-grid">
        ${entries.map(renderCard).join('')}
      </div>
    </section>
  `).join('');
}

function normalizedGroups(groups) {
  const defaults = [
    { id: 'apps', title: 'Apps', order: 100, system: true },
    { id: 'skills', title: 'Skills', order: 200, system: true },
    { id: 'tools', title: 'Tools', order: 300, system: true },
  ];
  const byId = new Map(defaults.map(group => [group.id, group]));
  (groups || []).forEach(group => {
    if (!group?.id) return;
    const existing = byId.get(group.id);
    byId.set(group.id, { ...existing, ...group });
  });
  return [...byId.values()].sort((a, b) => (a.order || 0) - (b.order || 0) || String(a.id).localeCompare(String(b.id)));
}

function defaultGroupForType(type) {
  if (type === 'tool') return 'tools';
  if (type === 'skill') return 'skills';
  return 'apps';
}

function moduleGroupTitle(group) {
  if (group.system && ['apps', 'tools', 'skills'].includes(group.id)) {
    return t(`groups.${group.id}`, group.title);
  }
  return group.title || formatName(group.id);
}

export function moduleTypeTitle(type) {
  const normalized = ['app', 'tool', 'skill'].includes(type) ? type : 'app';
  return t(`types.${normalized}`, normalized[0].toUpperCase() + normalized.slice(1));
}

// Exported for the Dexus Engine table, where the per-module API button lives.
export async function openAppAPIModal(name) {
  const modal = document.getElementById('appAPIModal');
  const title = document.getElementById('appAPIModalTitle');
  const body = document.getElementById('appAPIModalBody');
  if (!modal || !body) return;
  const generation=++appAPILoadGeneration;
  modal.dataset.name = name;
  title.textContent = `${moduleDisplayName(name)} — API`;
  body.innerHTML = '<div class="versions-loading">Loading API contract…</div>';
  modal.classList.remove('hidden');
  try {
    const registry = await api('GET', '/api/v1/bus/registry');
    if (modal.dataset.name !== name||generation!==appAPILoadGeneration) return;
    const app = (registry.apps || []).find(item => item.app === name);
    if (!app) {
      body.innerHTML = '<div class="api-empty">This app has no callable API declaration.</div>';
      return;
    }
    renderAppAPI(body, app);
  } catch (error) {
    if(modal.dataset.name===name&&generation===appAPILoadGeneration)body.textContent = `Could not load API contract: ${error.message}`;
  }
}

function closeAppAPIModal() {
  ++appAPILoadGeneration;
  const modal = document.getElementById('appAPIModal');
  modal?.classList.add('hidden');
  if (modal) delete modal.dataset.name;
}

function renderAppAPI(body, app) {
  if (app.api_error) {
    body.innerHTML = `<div class="api-contract-error">${esc(app.api_error)}</div>`;
    return;
  }
  const contract = currentAppContract(app.api);
  const tools = contract?.tools || [];
  const skills = contract?.skills || [];
  body.innerHTML = `
    <div class="api-contract-summary">
      <span class="api-pill">${app.signed ? 'Signed' : 'Unsigned'}</span>
      <span class="api-pill">${tools.length} tools</span>
      <span class="api-pill">${skills.length} skills</span>
    </div>
    <h4 class="api-contract-heading">Exposed tools</h4>
    <div class="api-contract-list">
      ${tools.length ? tools.map(tool => `
        <div class="api-contract-row">
          <div><strong>${esc(tool.name)}</strong> <span class="api-effect api-effect--${esc(tool.side_effects)}">${esc(tool.side_effects)}</span></div>
          <div>${esc(tool.description || '')}</div>
        </div>`).join('') : '<div class="api-empty">No tools are exposed.</div>'}
    </div>
    <h4 class="api-contract-heading">Exposed skills</h4>
    <div class="api-contract-list">
      ${skills.length ? skills.map(skill => `
        <div class="api-contract-row">
          <div><strong>${esc(skill.name)}</strong> <span class="api-effect api-effect--${esc(skill.side_effects)}">${esc(skill.side_effects)}</span></div>
          <div>${esc(skill.description || '')}</div>
          <div>${(skill.steps || []).length} sequential capability steps</div>
        </div>`).join('') : '<div class="api-empty">No skills are exposed.</div>'}
    </div>
  `;
}

export async function openVersionsModal(name) {
  const modal = document.getElementById('versionsModal');
  const title = document.getElementById('versionsModalTitle');
  const body = document.getElementById('versionsModalBody');
  if (!modal || !body) return;
  const refresh = modal.dataset.name === name && !modal.classList.contains('hidden');
  if (refresh && versionsPrune?.name === name) {
    // An open preview follows the archive; a running deletion refreshes the
    // list itself once its outcome is known.
    versionsPrune.stale = true;
    if (['loading', 'preview'].includes(versionsPrune.stage)) void loadVersionsPrune(versionsPrune);
    return;
  }
  if (!refresh) {
    resetVersionsPrune();
    setVersionsPruneOpen(false);
  }
  const generation = ++versionsLoadGeneration;
  modal.dataset.name = name;
  if (title) bindText(title, tr => fillTemplate(tr('versions.title', '{name} — versions'), { name: moduleDisplayName(name) }));
  renderVersionsMessage(body, 'versions-loading', 'versions.loading', 'Loading versions…');
  modal.classList.remove('hidden');
  try {
    const data = await api('GET', `/api/v1/modules/${encodeURIComponent(name)}/versions`);
    if (versionsLoadGeneration === generation && modal.dataset.name === name) renderVersionsModal(data);
  } catch (error) {
    if (versionsLoadGeneration === generation && modal.dataset.name === name) {
      renderVersionsMessage(body, 'versions-load-failed', 'versions.load_failed', 'Could not load versions: {error}', { error: error.message });
      setVersionsPruneOpen(false);
    }
  }
}

function closeVersionsModal() {
  versionsLoadGeneration++;
  resetVersionsPrune();
  const modal = document.getElementById('versionsModal');
  modal?.classList.add('hidden');
  if (modal) delete modal.dataset.name;
}

function refreshOpenVersions(name) {
  const modal = document.getElementById('versionsModal');
  if (!name || modal?.dataset.name !== name || modal.classList.contains('hidden')) return;
  // Archive membership can change while the active package metadata is exact
  // and unchanged. The modal's existing generation fences protect this read
  // against closing it, selecting another app or a later archive event.
  void openVersionsModal(name);
}

function refreshOpenAppMetadata(names) {
  for (const [id, open, close] of [['appAPIModal', openAppAPIModal, closeAppAPIModal], ['versionsModal', openVersionsModal, closeVersionsModal]]) {
    const modal = document.getElementById(id), name = modal?.dataset.name;
    if (!name || !names.includes(name) || modal.classList.contains('hidden')) continue;
    if (getModuleMetadata(name)) void open(name);
    else close();
  }
}

// One line in place of the list: loading, a failed read, an empty archive.
function renderVersionsMessage(body, className, key, fallback, values) {
  const line = document.createElement('div');
  line.className = className;
  bindText(line, tr => fillTemplate(tr(key, fallback), values));
  body.replaceChildren(line);
}

// A fixed caption of the generated list carries its key as static markup does,
// with its English default, so every language change translates it again —
// also after setButtonBusy has put a button back from its saved markup, which
// a bindText binding would not survive. Text naming a version is bound instead.
function versionsCaption(tag, key, fallback, attributes = '') {
  return `<${tag}${attributes} data-i18n="${key}" data-i18n-default="${esc(fallback)}">${esc(t(key, fallback))}</${tag}>`;
}

function versionsHint(key, fallback) {
  return `title="${esc(t(key, fallback))}" data-i18n-title="${key}" data-i18n-title-default="${esc(fallback)}"`;
}

function renderVersionsModal(data) {
  const body = document.getElementById('versionsModalBody');
  if (!body) return;
  const versions = Array.isArray(data.versions) ? data.versions : [];
  versionsListData = data;
  setVersionsPruneOpen(versions.length > 0);
  if (!versions.length) {
    renderVersionsMessage(body, 'versions-empty', 'versions.empty', 'No archived versions are available.');
    showVersionsPruneOutcome(body, data.name);
    return;
  }
  // The markup keeps the layout of the desktop table exactly; the classes only
  // give the phone layout (mobile-layout.css) its hooks.
  body.innerHTML = `
    <div class="versions-summary"></div>
    <table class="versions-table versions-list">
      <thead><tr>${versionsCaption('th', 'versions.col_version', 'Version')}${versionsCaption('th', 'versions.col_channel', 'Channel')}${versionsCaption('th', 'versions.col_size', 'Size')}<th></th></tr></thead>
      <tbody>${versions.map(release => `
        <tr data-version="${esc(release.version)}" data-channel="${esc(release.channel || 'stable')}" data-download="${esc(release.download_url)}">
          <td class="versions-list-version"><strong>v${esc(release.version)}</strong>${release.active ? versionsCaption('span', 'versions.badge_active', 'active', ' class="version-badge version-badge--active"') : ''}${release.latest ? versionsCaption('span', 'versions.badge_latest', 'latest', ' class="version-badge version-badge--latest"') : ''}</td>
          <td class="versions-list-channel">${esc(release.channel || 'stable')}</td>
          <td class="versions-list-size">${formatBytes(release.size)}</td>
          <td class="versions-list-actions"><div class="versions-table-actions">
            ${release.active ? '' : `<button class="btn btn--sm btn--success version-activate">${versionsCaption('span', 'versions.use', 'Use this version')}</button>`}
            <button class="btn btn--sm version-edit">${versionsCaption('span', 'versions.edit_from', 'Edit from this')}</button>
            <button class="btn btn--sm version-export">${versionsCaption('span', 'versions.export', 'Export')}</button>
            <button class="btn btn--sm btn--danger version-delete" ${release.active
              ? `disabled ${versionsHint('versions.delete_active_hint', 'Switch to another version before deleting this one')}`
              : versionsHint('versions.delete_hint', 'Delete this archived version')}>${versionsCaption('span', 'agent.delete', 'Delete')}</button>
          </div></td>
        </tr>`).join('')}</tbody>
    </table>`;
  bindText(body.querySelector('.versions-summary'), tr => fillTemplate(tr('versions.summary', 'Active: v{active} · Latest: v{latest}'),
    { active: data.active_version || '—', latest: data.latest_version || '—' }));
  body.querySelectorAll('tr[data-version]').forEach(row => {
    const version = row.dataset.version;
    const channel = row.dataset.channel;
    row.querySelector('.version-edit')?.addEventListener('click', () => {
      closeVersionsModal();
      void window.__APP__?.editAppVersion?.(data.name, version, channel);
    });
    row.querySelector('.version-export')?.addEventListener('click', event =>
      exportVersion(data.name, version, row.dataset.download, event.currentTarget, channel));
    row.querySelector('.version-activate')?.addEventListener('click', event => activateVersion(data.name, version, event.currentTarget, channel));
    row.querySelector('.version-delete')?.addEventListener('click', event => deleteVersion(data.name, version, event.currentTarget, channel));
  });
  showVersionsPruneOutcome(body, data.name);
}

// ── Delete old versions ─────────────────────────────────────────────────────
// Archived versions are deleted only by explicit user action.
// The host previews which versions the bulk action would delete and why the
// others stay (the active one and the latest of each channel); one
// confirmation sends exactly that list, and the host decides each version again
// at that moment. Nothing here runs without the person's click.

function setVersionsPruneOpen(enabled) {
  const button = document.getElementById('versionsPruneOpen');
  if (!button) return;
  button.disabled = !enabled || !!versionsPrune;
  // While the preview is open its own heading names the action.
  button.classList.toggle('hidden', !!versionsPrune);
}

function showVersionsPruneOutcome(body, name) {
  if (versionsPruneOutcome?.name === name) body.prepend(pruneResultElement(versionsPruneOutcome.outcome, formatBytes));
}

function resetVersionsPrune() {
  versionsPrune = null;
  versionsPruneOutcome = null;
  versionsListData = null;
  setVersionsPruneFooter(null);
}

function setVersionsPruneFooter(state) {
  const footer = document.getElementById('versionsPruneFooter');
  const cancel = document.getElementById('versionsPruneCancel');
  const confirm = document.getElementById('versionsPruneConfirm');
  if (!footer || !cancel || !confirm) return;
  footer.classList.toggle('hidden', !state);
  if (!state) return;
  const count = state.preview ? pruneRequestItems(state.preview).length : 0;
  const running = state.stage === 'deleting' || state.stage === 'checking';
  cancel.disabled = running;
  confirm.disabled = state.stage !== 'preview' || !count;
  confirm.classList.toggle('hidden', !count);
  if (running) bindText(confirm, tr => `${tr('engine.status_deleting', 'Deleting')}…`);
  else bindText(confirm, tr => fillTemplate(tr('versions.prune_confirm', 'Delete versions ({count})'), { count }));
}

function versionsPruneShown(state, generation) {
  const modal = document.getElementById('versionsModal');
  return versionsPrune === state && (generation === undefined || generation === versionsLoadGeneration) &&
    modal?.dataset.name === state.name && !modal.classList.contains('hidden');
}

async function startVersionsPrune(name) {
  if (versionsPrune) return;
  const state = { name, stage: 'loading', preview: null, stale: false };
  versionsPrune = state;
  versionsPruneOutcome = null;
  setVersionsPruneOpen(false);
  await loadVersionsPrune(state);
}

async function loadVersionsPrune(state) {
  const body = document.getElementById('versionsModalBody');
  if (!body || versionsPrune !== state) return;
  const generation = ++versionsLoadGeneration;
  const first = !state.preview;
  state.stage = 'loading';
  setVersionsPruneFooter(state);
  if (first) renderPruneMessage(body, 'versions.prune_loading', 'Checking which versions can be deleted…');
  try {
    const preview = await api('GET', `/api/v1/modules/${encodeURIComponent(state.name)}/versions/prune`);
    if (!versionsPruneShown(state, generation)) return;
    state.preview = preview;
    renderPrunePreview(body, preview, formatBytes);
  } catch (error) {
    if (!versionsPruneShown(state, generation)) return;
    state.preview = null;
    renderPruneFailure(body, error.message);
  }
  state.stage = 'preview';
  setVersionsPruneFooter(state);
  if (first) document.getElementById('versionsPruneCancel')?.focus({ preventScroll: true });
}

function cancelVersionsPrune() {
  const state = versionsPrune;
  if (!state || state.stage === 'deleting' || state.stage === 'checking') return;
  versionsPrune = null;
  versionsLoadGeneration++;
  setVersionsPruneFooter(null);
  if (versionsListData?.name !== state.name) { void openVersionsModal(state.name); return; }
  renderVersionsModal(versionsListData);
  document.getElementById('versionsPruneOpen')?.focus({ preventScroll: true });
  // The archive changed while the preview was open: read the list again.
  if (state.stale) refreshOpenVersions(state.name);
}

async function confirmVersionsPrune() {
  const state = versionsPrune;
  if (!state || state.stage !== 'preview' || !state.preview) return;
  const items = pruneRequestItems(state.preview);
  if (!items.length) return;
  const { name } = state;
  const path = `/api/v1/modules/${encodeURIComponent(name)}/versions/prune`;
  state.stage = 'deleting';
  setVersionsPruneFooter(state);
  let outcome;
  try {
    // No client deadline: one confirmation can take minutes on a slow share.
    // An answer that is cut off is checked below, never sent again.
    outcome = await api('POST', path, { versions: items }, 0);
  } catch (error) {
    if (error?.status) outcome = { error: error.message };
    else {
      state.stage = 'checking';
      const body = document.getElementById('versionsModalBody');
      if (body && versionsPruneShown(state)) {
        setVersionsPruneFooter(state);
        renderPruneMessage(body, 'versions.prune_checking', 'No response arrived. Checking the version list…');
      }
      try {
        const listed = await api('GET', `/api/v1/modules/${encodeURIComponent(name)}/versions`);
        outcome = { reconciled: reconcilePrune(items, listed?.versions) };
      } catch (readError) {
        outcome = { unknown: readError?.message || String(readError) };
      }
    }
  }
  const shown = versionsPruneShown(state);
  if (versionsPrune === state) versionsPrune = null;
  if (shown) {
    versionsPruneOutcome = { name, outcome };
    setVersionsPruneFooter(null);
  } else {
    showToast(pruneResultToast(t, outcome, formatBytes), outcome.error || outcome.unknown ? 'error' : 'info');
  }
  await refreshVersionViews(name);
  if (shown && versionsPruneOutcome?.name === name) document.getElementById('versionsPruneOpen')?.focus({ preventScroll: true });
}

// Archived and installed exports share the same verified save/receipt contract.
function archivedVersionURL(url, channel) {
  if (!channel) return url;
  const target = new URL(url, window.location.href);
  target.searchParams.set('channel', channel);
  return `${target.pathname}${target.search}${target.hash}`;
}

async function exportVersion(name, version, url, button, channel = '') {
  if (getPackageSaveState()?.blocked) {
    requestPackageSaveStatus(); showToast(t('package_save.busy'), 'warning'); return;
  }
  const showResult = saved => {
    if (saved.state === 'completed') showToast(`${moduleDisplayName(name)} v${version}: ${t('package_save.completed')}`, 'success');
    else if (saved.state === 'requested') showToast(t('package_save.requested'), 'info');
    else if (saved.state === 'unknown') showToast(t('package_save.unknown'), 'warning');
    else if (saved.state === 'failed') showToast(`${t('package_save.failed')}: ${saved.code}`, 'error');
  };
  const exporting = tr => tr('package_save.exporting', 'Exporting…');
  const feedback = createPackageSaveFeedback(button, {
    setBusy: (busy, label) => setButtonBusy(button, busy, label || exporting),
    onLateResult: showResult, refreshLabel: t('modal.refresh'), unknownLabel: t('package_save.unknown'),
  });
  setButtonBusy(button, true, exporting);
  try {
    showResult(await savePackageResponse(null, `${name}-${version}.qbox`, {
      exportURL: archivedVersionURL(url, channel), onState: feedback.onState,
    }));
  } catch (error) {
    // The picker throws AbortError when the user closes it — not a failure.
    if (error?.name !== 'AbortError') showToast(`${t(error.code === 'save_busy' ? 'package_save.busy' : 'package_save.failed')}: ${error.message}`, 'error');
  } finally {
    feedback.finish();
  }
}

async function activateVersion(name, version, button, channel = '') {
  if (button?.disabled || versionActivations.get(name)?.pending) return;
  const entry = openApps.get(name);
  if (entry) { clearTimeout(entry.reloadTimer); entry.reloadTimer = 0; }
  const activation = {
    pending: true, version, reload: true,
    loading: versionActivations.get(name)?.loading,
    tab: entry && !entry.background ? {
      active: activeAppName === name, selection: appTabSelectionRevision,
      order: [...openApps.keys()], returnSection: entry.returnSection,
    } : versionActivations.get(name)?.tab,
  };
  versionActivations.set(name, activation);
  setButtonBusy(button, true, tr => tr('versions.switching', 'Switching…'));
  try {
    const result = await api('POST', archivedVersionURL(`/api/v1/modules/${encodeURIComponent(name)}/versions/${encodeURIComponent(version)}/activate`, channel), null, MODULE_START_TIMEOUT_MS);
    const warnings = [
      ['restart_error', 'versions.restart_failed', 'Application could not start: {error}'],
      ['config_restore_error', 'versions.config_restore_failed', 'Runtime settings could not be restored: {error}'],
      ['archive_error', 'versions.archive_failed', 'Archive update failed: {error}'],
      ['cleanup_error', 'versions.package_cleanup_pending', 'Package cleanup is pending: {error}'],
    ].filter(([field]) => result[field]).map(([field, key, fallback]) => fillTemplate(t(key, fallback), { error: result[field] }));
    const selected = fillTemplate(t('versions.selected', '{name} v{version} selected'), { name: moduleDisplayName(name), version: result.version || version });
    if (warnings.length) showToast(`${selected}. ${warnings.join('; ')}`, 'warning');
    else if (result.restart_pending) showToast(`${selected}. ${t('versions.starting', 'Application is starting…')}`, 'info');
    else showToast(selected, 'success');
  } catch (error) {
    showToast(fillTemplate(t('versions.switch_failed', 'Version switch failed: {error}'), { error: formatFriendlyError(error, t) }), 'error');
    // A transport failure can arrive after commit. Repair the actual runtime
    // without guessing which package is now installed or retrying the POST.
    activation.version = '';
  } finally {
    activation.pending = false;
    await refreshVersionViews(name);
    setButtonBusy(button, false);
  }
}

async function deleteVersion(name, version, button, channel = '') {
  if (button?.disabled) return;
  setButtonBusy(button, true, tr => `${tr('engine.status_deleting', 'Deleting')}…`);
  let result;
  try {
    result = await api('DELETE', archivedVersionURL(`/api/v1/modules/${encodeURIComponent(name)}/versions/${encodeURIComponent(version)}`, channel));
  } catch (error) {
    showToast(fillTemplate(t('versions.delete_failed', 'Could not delete version: {error}'), { error: formatFriendlyError(error, t) }), 'error');
    setButtonBusy(button, false);
    return;
  }
  showToast(fillTemplate(t('versions.deleted', '{name} v{version} deleted'), { name: moduleDisplayName(name), version }), 'success');
  if (result.cleanup_error) showToast(fillTemplate(t('versions.archive_cleanup_pending', 'Archive cleanup pending: {error}'), { error: result.cleanup_error }), 'warning');
  await refreshVersionViews(name);
}

async function refreshVersionViews(name) {
  // A refresh failure cannot turn a committed mutation into a failed action.
  try { await refreshAppsState(); }
  catch (error) { showToast(fillTemplate(t('versions.refresh_failed', 'Could not refresh apps: {error}'), { error: formatFriendlyError(error, t) }), 'error'); }
  if (document.getElementById('versionsModal')?.dataset.name === name) await openVersionsModal(name);
}

function formatBytes(value) {
  const bytes = Number(value) || 0;
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

async function startApp(name, card = null) {
  if (hasPending(name)) return;
  const label = moduleDisplayName(name);
  // Lock the card synchronously in the click's own tick: Start stays in place,
  // dimmed and disabled, until the re-render shows Stop. The status reads
  // "Starting..." at once: waiting for the next status snapshot to say it left
  // the row empty for as long as that request took, seconds after an install.
  setPending(name, 'starting');
  setCardBusy(card, true);
  const status = card?.querySelector('.app-card-status');
  if (status) {
    status.removeAttribute('title');
    bindText(status, tr => tr('apps.state_starting', 'Starting...'));
  }
  showToast(`Starting ${label}...`, 'info');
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
    await waitForModuleStatus(name, 'running', MODULE_READY_TIMEOUT_MS);
    clearPending(name);
    await refreshAppsState();
    showToast(`${label} started`, 'success');
  } catch (e) {
    if (!reportDependencyError(e)) {
      if (startAccepted && !e?.hostError && !e?.statusReadFailed) await stopModuleAfterFailedStart(name);
      showToast(`Start failed: ${formatFriendlyError(e, t)}`, 'error');
    }
    clearPending(name);
    setCardBusy(card, false);
    await refreshAppsState();
  } finally {
    // The card is usually replaced by loadApps. If that reload failed or was
    // superseded, the existing card must not keep saying "Starting...".
    if (status?.isConnected) {
      const modules = currentModuleStatus()?.modules;
      const list = Array.isArray(modules) ? modules : Object.values(modules || {});
      const running = list.find(module => module.name === name)?.status === 'running';
      bindText(status, tr => running ? tr('apps.state_running', 'Running') : tr('apps.state_stopped', 'Stopped'));
    }
  }
}

async function stopApp(name, card = null) {
  if (hasPending(name)) return;
  const label = moduleDisplayName(name);
  // Lock the card synchronously in the click's own tick: Stop stays in place,
  // dimmed and disabled, until the module has stopped and the card re-renders
  // with Start.
  setPending(name, 'stopping');
  setCardBusy(card, true);
  const status = card?.querySelector('.app-card-status');
  if (status) bindText(status, tr => tr('apps.state_stopping', 'Stopping...'));
  try {
    await requestModuleStop(name);
    await waitForModuleStopped(name, 15000);
    // Refresh while still pending: an open app tab closes here, and the status
    // stream's own "stopped" notice stays quiet, so this stop owns the message.
    await refreshAppsState();
    clearPending(name);
    showToast(t('apps.stop_success', '{name} stopped').replace('{name}', label), 'info');
  } catch (e) {
    clearPending(name);
    setCardBusy(card, false);
    await refreshAppsState();
    showToast(`${t('apps.stop_failed', 'Stop failed')}: ${formatFriendlyError(e, t)}`, 'error');
  }
}

const openApps = new Map();
const appLaunchTails = new Map();
const backgroundFrameSnapshot = new Map();
const missingFrameRequests = new Map();
let appFramesDisposed = false;
let activeAppName = null;
let appTabSelectionRevision = 0;
let appDocking = null;
let appTransfer = null;
let moduleWindows = null;
function getModuleWindows() {
  if (moduleWindows || typeof window.nativeModuleWindowOpen !== 'function') return moduleWindows;
  moduleWindows = createModuleWindowHandoff({
    remove(name) {
      const entry = openApps.get(name);
      if (!entry || entry.closed || entry.background) return null;
      const snapshot = {name, port: entry.port, active: activeAppName, order: [...openApps.keys()],
        selection: appTabSelectionRevision, returnSection: entry.returnSection, layout: appDocking?.snapshot()};
      closeAppTab(name, {fallbackSection: entry.returnSection});
      snapshot.removed = appLaunchTails.get(name)?.catch(() => {});
      snapshot.section = currentSection();
      return snapshot;
    },
    async restore(snapshot) {
      if (!snapshot || openApps.has(snapshot.name)) return;
      let metadata;
      if (snapshot.recovered) {
        const status = await readModuleStatus();
        metadata = (Array.isArray(status.modules) ? status.modules : Object.values(status.modules || {})).find(value => value.name === snapshot.name);
        if (!metadata?.frontend || metadata.status !== 'running') return;
        snapshot.port = Number(metadata.port) || 0; snapshot.order = [...openApps.keys(),snapshot.name]; snapshot.returnSection = 'apps';
      }
      const entry = createAppEntry(snapshot.name, snapshot.port);
      if (!entry) return;
      entry.returnSection = snapshot.returnSection;
      const remaining = new Map(openApps); openApps.clear();
      for (const name of snapshot.order) if (remaining.has(name)) {openApps.set(name, remaining.get(name)); remaining.delete(name);}
      for (const [name, value] of remaining) openApps.set(name, value);
      if (snapshot.recovered ? !activeAppName && ['home','apps'].includes(currentSection()) : snapshot.selection === appTabSelectionRevision && snapshot.section === currentSection()) {
        activateAppTab(snapshot.active || snapshot.name, {automatic: true});
        appDocking?.restore(snapshot.layout); showSection('app-view');
      } else { appDocking?.render(); renderAppTabs(); }
      await entry.ready;
    },
    onError: reportAppOpenError,
  });
  return moduleWindows;
}

function getAppTransfer() {
  if (appTransfer) return appTransfer;
  const overlayRoot = document.getElementById('app-frames');
  if (!overlayRoot) return null;
  appTransfer = initAppTransfer({overlayRoot, label: () => t('apps.drag_data', 'Drag data'),
    getFrames: () => [...openApps].filter(([, entry]) => !entry.closed).map(([name, entry]) => ({
      name, iframe: entry.iframe, session: entry.frameSession,
      visible: !entry.background && !entry.frozenCover && currentSection() === 'app-view' && entry.iframe.classList.contains('active'),
    })),
  });
  return appTransfer;
}

function getAppDocking() {
  if (appDocking) return appDocking;
  const container = document.getElementById('app-frames'), bar = document.getElementById('app-tabs');
  if (!container || !bar) return null;
  appDocking = createAppDocking({container, bar, getEntries: () => {
    const entries = new Map(openApps);
    for (const [name, activation] of versionActivations) {
      if (!entries.has(name) && activation.loading) entries.set(name, {loading: activation.loading, loaded: false});
    }
    return entries;
  }, onSelect: name => activateAppTab(name), onChange: renderAppTabs, onDragStart: () => appTransfer?.cancel(),
  onDetach: typeof window.nativeModuleWindowOpen === 'function' ? async name => {
    try { await getModuleWindows()?.detach(name); }
    catch (error) {reportAppOpenError(error);}
  } : null,
  label: side => t(`apps.dock_${side}`, {left: 'Left', right: 'Right', top: 'Top', bottom: 'Bottom'}[side])});
  return appDocking;
}

function publicAppFrameURL(source) {
  const url = new URL(source, window.location.href);
  url.searchParams.delete('__multidex_cap');
  url.searchParams.delete('__multidex_app');
  return `${url.pathname}${url.search}${url.hash}`;
}

function reportAppOpenError(error) {
  // Closing a tab while its launch capability is still being minted is an
  // ordinary cancellation, not a launch failure worth surfacing as a toast.
  if (error?.name === 'AbortError' || reportDependencyError(error)) return;
  showToast(formatFriendlyError(error, t), 'error');
}

function createAppFrameLoadingState() {
  const loading = document.createElement('div');
  loading.className = 'app-frame-loading';
  loading.setAttribute('role', 'status');
  loading.setAttribute('aria-live', 'polite');

  const indicator = document.createElement('div');
  indicator.className = 'app-frame-loading-indicator';
  const ring = document.createElement('span');
  ring.className = 'apps-loading-ring';
  ring.setAttribute('aria-hidden', 'true');
  const label = document.createElement('span');
  label.className = 'apps-loading-label';
  label.textContent = t('home.loading', 'Loading...');
  indicator.append(ring, label);
  loading.appendChild(indicator);
  return loading;
}

// A close/reopen can overlap an expensive network-volume signature check.
// Serialize capability mints per app name so a late retired request can never
// invalidate the newer frame generation that the reopened tab is about to use.
function queueAppLaunch(name, launch) {
  const previous = appLaunchTails.get(name) || Promise.resolve();
  const current = previous.catch(() => {}).then(launch);
  appLaunchTails.set(name, current);
  const clear = () => {
    if (appLaunchTails.get(name) === current) appLaunchTails.delete(name);
  };
  // Handle both outcomes on this exact promise. Using an ignored finally()
  // would create a second rejecting promise and an unhandled-rejection leak.
  current.then(clear, clear);
  return current;
}

function appFrameCancelled(name) {
  const error = new Error(`App "${name}" was closed before it loaded`);
  error.name = 'AbortError';
  return error;
}

function requireCurrentAppEntry(name, entry) {
  if (appFramesDisposed || entry.closed || openApps.get(name) !== entry) throw appFrameCancelled(name);
  entry.launchGuard?.();
}

// An autostart card is an observation of the host's accepted startup work,
// never a second Start command. Keep the selected tab responsive while that
// work waits for verification, its process and finally its API. Closing the
// tab cancels only this wait and releases its per-app navigation tail.
function waitForStartingApp(entry, readinessTimeoutMs = 90_000) {
  const name = entry.iframe.dataset.appName;
  return new Promise((resolve, reject) => {
    let done = false, pollTimer = 0, deadline = 0;
    const probe = new AbortController();
    const finish = (error, module) => {
      if (done) return;
      done = true;
      clearTimeout(deadline);
      clearTimeout(pollTimer);
      probe.abort();
      entry.waitCancels.delete(cancel);
      if (error) reject(error);
      else resolve(module);
    };
    const cancel = () => finish(appFrameCancelled(name));
    entry.waitCancels.add(cancel);
    const poll = async () => {
      try {
        requireCurrentAppEntry(name, entry);
        let status;
        try {
          status = await readModuleStatus();
        } catch (_) {
          // A lost status response is not evidence that the host stopped its
          // startup work. The read itself has a transport deadline; reconnect
          // and continue observing without issuing a replacement Start.
          if (!done) pollTimer = window.setTimeout(poll, 1000);
          return;
        }
        if (done) return;
        requireCurrentAppEntry(name, entry);
        setVerifyRunning(!!status.verify?.running, status.verify?.autostart);
        const modules = Array.isArray(status.modules) ? status.modules : Object.values(status.modules || {});
        const module = modules.find(item => item.name === name);
        if (!module || !module.frontend) throw appFrameCancelled(name);
        if (module.status === 'error') throw new Error(module.lastError || module.last_error || `${name} failed to start`);
        const state = effectiveState(module);
        if (!['running', 'starting'].includes(state)) throw appFrameCancelled(name);
        // Verification may queue behind other packages for arbitrarily long.
        // Apply the API readiness deadline only once this module is running.
        if (module.status === 'running' && !deadline) {
          deadline = window.setTimeout(() => finish(new Error(`${name} did not become ready`)), readinessTimeoutMs);
        } else if (module.status !== 'running' && deadline) {
          clearTimeout(deadline);
          deadline = 0;
        }
        if (module.status === 'running' && (!module.port || await isModuleAPIReady(name, { signal: probe.signal }))) {
          if (done) return;
          requireCurrentAppEntry(name, entry);
          syncOpenAppFrameMetadata(module, { reload: false });
          finish(null, module);
          return;
        }
      } catch (error) {
        if (done) return;
        finish(error);
        return;
      }
      if (!done) pollTimer = window.setTimeout(poll, 500);
    };
    void poll();
  });
}

// Every navigation for one tab goes through the same session hand-off. Keep
// the freshly minted session local until the entry identity is rechecked: a
// retired request must revoke only itself, never overwrite the reopened tab's
// revocation handle.
async function mintAppFrameSource(entry, options = {}) {
  const name = entry.iframe.dataset.appName;
  requireCurrentAppEntry(name, entry);
  const previousSession = entry.frameSession;
  let nextSession = '';
  let nextMinted = 0;
  const source = await moduleFrameSource(name, entry.baseURL, {
    ...options,
    frame: entry.iframe,
    onSession: (session, minted) => { nextSession = session; nextMinted = minted || 0; },
    onRetired: reason => appFrameRetired(entry, nextSession, reason),
  });
  try {
    requireCurrentAppEntry(name, entry);
  } catch (error) {
    await revokeAppFrameSession(name, nextSession);
    throw error;
  }
  if (previousSession && previousSession !== nextSession) {
    await revokeAppFrameSession(name, previousSession);
    try {
      requireCurrentAppEntry(name, entry);
    } catch (error) {
      await revokeAppFrameSession(name, nextSession);
      throw error;
    }
  }
  entry.frameSession = nextSession;
  entry.frameMinted = nextMinted;
  appTransfer?.refresh();
  return source;
}

// The host refused to renew this frame's session for good. Another window
// holding the module freezes it; a changed module or a forgotten session (a
// host restart) is replaced.
function appFrameRetired(entry, session, reason) {
  const name = entry.iframe.dataset.appName;
  if (entry.closed || openApps.get(name) !== entry || entry.frameSession !== session) return;
  if (reason === 'superseded') freezeAppFrame(entry);
  else if (reason === 'revision') reloadAppView(name);
  else recoverAppFrame(entry);
}

// A forgotten session is replaced at most once per two minutes per app, and
// only while no other window uses the app: two windows recovering after a host
// restart must not take it from each other. The one that loses freezes.
const FRAME_RECOVERY_INTERVAL_MS = 120_000;
const frameRecoveries = new Map();
function recoverAppFrame(entry) {
  const name = entry.iframe.dataset.appName;
  if (entry.recoveryTimer) return;
  const last = frameRecoveries.get(name);
  const wait = last === undefined ? 0 : Math.max(0, last + FRAME_RECOVERY_INTERVAL_MS - Date.now());
  entry.recoveryTimer = window.setTimeout(() => {
    entry.recoveryTimer = 0;
    if (entry.closed || openApps.get(name) !== entry) return;
    frameRecoveries.set(name, Date.now());
    void reloadAppFrame(entry, { ifUnowned: true }).catch(error => {
      if (error?.code === 'frame_owned') freezeAppFrame(entry);
      // A host still starting up is tried again after the interval.
      else if (error?.name !== 'AbortError' && !reportDependencyError(error)) recoverAppFrame(entry);
    });
  }, wait);
}

function isAppFrameFrozen(name, entry) {
  if (!entry || entry.closed) return true;
  if (entry.frozenCover || (entry.frozenSession && entry.frozenSession === entry.frameSession)) return true;
  if (entry.iframe?.inert || entry.iframe?.classList?.contains('app-iframe--frozen')) return true;
  if (entry.frameSession && appFrameSessionRetired(name, entry.frameSession)) return true;
  return false;
}

function assertDebugFrameCurrent(name, entry, expected = null) {
  requireCurrentAppEntry(name, entry);
  if (isAppFrameFrozen(name, entry)) {
    throw new Error(`App "${name}" frame is frozen or owned by another window; select its active window target`);
  }
  if (!entry.iframe?.isConnected || !entry.loaded) {
    throw new Error(`App "${name}" document is unavailable`);
  }
  if (expected) {
    if (entry.frameSession !== expected.session || entry.documentRevision !== expected.documentRevision
        || getAppDebugBridgeRevision(entry.iframe) !== expected.bridgeRevision) {
      throw new Error(`App "${name}" document changed before action dispatch`);
    }
    if (expected.origin && new URL(entry.iframe.src, window.location.href).origin !== expected.origin) {
      throw new Error('App frame changed during the native click hand-off');
    }
    const currentDoc = readSameOriginDocument(entry.iframe);
    if (expected.sameOriginDoc && currentDoc !== expected.sameOriginDoc) {
      throw new Error(`App "${name}" document changed before action dispatch`);
    }
  }
}

// A frozen frame keeps its last picture, dimmed and out of reach of pointer
// and keyboard, under the docking preview's fill with a Reload button.
function freezeAppFrame(entry) {
  const name = entry.iframe.dataset.appName;
  if (entry.closed || !entry.frameSession) return;
  retireAppFrameSession(name, entry.frameSession);
  entry.frozenSession = entry.frameSession;
  entry.documentRevision = (entry.documentRevision || 0) + 1;
  rejectAppDebugPending(entry.iframe, `App "${name}" frame was frozen because another window took ownership`);
  if (entry.frozenCover) return;
  const cover = createFrozenAppCover(entry);
  entry.frozenCover = cover;
  const hadFocus = document.activeElement === entry.iframe;
  entry.iframe.setAttribute('inert', '');
  entry.iframe.setAttribute('tabindex', '-1');
  entry.iframe.classList.add('app-iframe--frozen');
  document.getElementById('app-frames')?.appendChild(cover);
  // Keystrokes meant for the module must not press Reload.
  if (hadFocus) cover.focus({ preventScroll: true });
  getAppDocking()?.render();
  getAppTransfer()?.refresh();
}

function unfreezeAppFrame(entry) {
  if (!entry.frozenCover) return;
  entry.frozenCover.remove();
  entry.frozenCover = null;
  entry.frozenSession = '';
  entry.iframe.removeAttribute('inert');
  entry.iframe.removeAttribute('tabindex');
  entry.iframe.classList.remove('app-iframe--frozen');
  getAppDocking()?.render();
  getAppTransfer()?.refresh();
}

function createFrozenAppCover(entry) {
  const cover = document.createElement('div');
  cover.className = 'app-frame-frozen';
  cover.dataset.appName = entry.iframe.dataset.appName;
  cover.tabIndex = -1;
  cover.setAttribute('role', 'group');
  const panel = document.createElement('div');
  panel.className = 'app-frame-frozen-panel';
  const message = document.createElement('p');
  message.className = 'app-frame-frozen-message';
  message.id = `app-frame-frozen-${entry.iframe.dataset.appName}`;
  message.setAttribute('role', 'status');
  bindText(message, tr => tr('apps.frame_taken', 'Opened in another window'));
  cover.setAttribute('aria-labelledby', message.id);
  const reload = document.createElement('button');
  reload.type = 'button';
  reload.className = 'btn btn--sm app-frame-frozen-reload';
  bindText(reload, tr => tr('apps.frame_reload', 'Reload'));
  reload.addEventListener('click', () => {
    reload.disabled = true;
    void reloadAppFrame(entry).catch(error => {
      if (error?.name !== 'AbortError' && !reportDependencyError(error)) showToast(`Reload failed: ${formatFriendlyError(error, t)}`, 'error');
    }).then(() => { reload.disabled = false; });
  });
  panel.append(message, reload);
  cover.append(panel);
  return cover;
}

// createAppEntry builds the live iframe and its capability hand-off for one
// app. A background entry is a fully real frame — frame-transport tool
// handlers register and signed-payload verification runs right after start —
// just without a tab: the tab appears only when the app is deliberately
// opened (a user click, or the agent starting a real "app").
const frameLane = createBackgroundLane();

function createAppEntry(name, port, background = false, waitForStart = false, launchOptions = {}) {
  const frames = document.getElementById('app-frames');
  if (!frames) return null;
  const isWebOnly = !port || Number.isNaN(port) || port === 0;
  const iframe = configureAppFrame(document.createElement('iframe'), name);
  iframe.title = moduleDisplayName(name);
  iframe.className = 'app-iframe';
  prepareAppDebugProbe(iframe, name);
  const loading = createAppFrameLoadingState();
  const baseURL = isWebOnly ? `/modules/${name}/index.html` : `/v1/${encodeURIComponent(name)}/`;
  const section = document.querySelector('.content-section.active')?.id?.replace(/^section-/, '');
  const entry = {
    iframe, loading, baseURL, port: isWebOnly ? 0 : port, reloadTimer: 0,
    loaded: false, sourceAssigned: false, closed: false, background, startupWaiting: waitForStart,
    lastURL: baseURL, frameSession: '', frameMinted: 0, documentRevision: 0, startTime: '', waitCancels: new Set(),
    frozenCover: null, frozenSession: '', recoveryTimer: 0,
    // A call waits for a recovered frame: only the ordinary ones queue up.
    lane: background && !launchOptions.ifUnowned ? frameLane.enter() : null,
    launchGuard: launchOptions.assertCurrent,
    displayName: moduleDisplayName(name),
    returnSection: section === 'home' || section === 'apps' ? section : 'apps',
  };
  iframe.addEventListener('load', () => {
    if (!entry.sourceAssigned || entry.closed) return;
    entry.documentRevision += 1;
    // A document of a newer session replaced the frozen one.
    if (entry.frozenCover && entry.frameSession !== entry.frozenSession) unfreezeAppFrame(entry);
    entry.loaded = true;
    entry.loading?.remove();
    entry.loading = null;
    getAppTransfer()?.refresh();
    if (entry?.debug) installAppDebugProbe(iframe, name);
  });
  // Paint before capability minting starts. Signed-payload verification is
  // intentionally a launch boundary and can take seconds on a network share,
  // but the click must still create and select its tab in this same turn.
  frames.appendChild(loading);
  openApps.set(name, entry);
  // Repeated clicks share this exact work. The iframe remains detached until
  // it has a real source, so an about:blank load cannot hide the loader.
  entry.ready = queueAppLaunch(name, async () => {
    try {
      await entry.lane?.ready;
      if (entry.startupWaiting) {
        await waitForStartingApp(entry);
        entry.startupWaiting = false;
      }
      requireCurrentAppEntry(name, entry);
      if (launchOptions.reconcile) await launchOptions.reconcile();
      requireCurrentAppEntry(name, entry);
      const source = await mintAppFrameSource(entry, {ifUnowned: !!launchOptions.ifUnowned && entry.background}).catch(error => {
        // Opened on purpose while the background request was on its way: take the app.
        if (error?.code !== 'frame_owned' || entry.background) throw error;
        return mintAppFrameSource(entry);
      });
      if (launchOptions.reconcile) await launchOptions.reconcile();
      requireCurrentAppEntry(name, entry);
      entry.sourceAssigned = true;
      entry.lastURL = publicAppFrameURL(setAppFrameSource(iframe, source));
      frames.appendChild(iframe);
      getAppDocking()?.render();
      getAppTransfer()?.refresh();
    } catch (error) {
      if (openApps.get(name) === entry) {
        closeAppTab(name, { fallbackSection: entry.returnSection });
      } else {
        entry.closed = true;
        releaseAppDebugProbe(iframe);
        entry.loading?.remove();
        iframe.remove();
      }
      throw error;
    } finally { entry.lane?.leave(); }
  });
  return entry;
}

// A host call can reach a never-opened module before Library has reconciled
// its first status. Re-read the host and mount only this missing background
// frame. Never start a stopped app, select a tab, or reclaim another window.
function recoverMissingAppFrame(name) {
  const request = {};
  missingFrameRequests.set(name, request);
  let entry;
  const current = () => {
    if (appFramesDisposed || missingFrameRequests.get(name) !== request || moduleWindows?.has(name)) throw appFrameCancelled(name);
    if (entry?.startTime && request.startTime && !sameAppProcessEpoch(entry.startTime, request.startTime)) throw appFrameCancelled(name);
  };
  // SSE may be delayed from a retired process. Confirm a contradictory event
  // with current host state before abandoning a freshly minted frame. Epochs
  // are identities, not ordered wall-clock timestamps (clock rollback is valid).
  const reconcile = async () => {
    if (request.checking) return request.checking;
    const check = async () => {
      while (request.observedEpoch && request.startTime && !sameAppProcessEpoch(request.observedEpoch, request.startTime)) {
        const revision = request.epochRevision;
        const snapshot = await readModuleStatus();
        current();
        const status = currentModuleStatus(snapshot);
        const modules = Array.isArray(status.modules) ? status.modules : Object.values(status.modules || {});
        const module = modules.find(value => value?.name === name);
        if (!module?.frontend || module.status !== 'running' || !sameAppProcessEpoch(module.start_time, request.startTime)) throw appFrameCancelled(name);
        if (revision === request.epochRevision) request.observedEpoch = request.startTime;
      }
    };
    request.checking = check().finally(() => { request.checking = null; });
    return request.checking;
  };
  request.promise = (async () => {
    const snapshot = await readModuleStatus();
    await getModuleWindows()?.ready;
    current();
    const status = currentModuleStatus(snapshot);
    const modules = Array.isArray(status.modules) ? status.modules : Object.values(status.modules || {});
    const module = modules.find(value => value?.name === name);
    if (!module?.frontend || module.status !== 'running' || versionActivations.get(name)?.pending) return;
    request.startTime = module.start_time;
    current();
    await reconcile();
    current();
    entry = openApps.get(name);
    if (!entry) {
      entry = createAppEntry(name, Number(module.port) || 0, true, false, {ifUnowned: true, assertCurrent: current, reconcile});
      syncOpenAppFrameMetadata(module, {reload: false});
    }
    if (entry) await waitForAppFrame(entry);
  })().catch(error => {
    // Ownership refusals and a disappearing module are ordinary reconciliation
    // outcomes. A failed read/mint can retry on the next bounded host request.
    if (error?.name !== 'AbortError' && error?.code !== 'frame_owned') reportDependencyError(error);
  }).finally(() => {
    if (entry?.launchGuard === current) entry.launchGuard = null;
    if (missingFrameRequests.get(name) === request) missingFrameRequests.delete(name);
  });
  return request.promise;
}

// ensureBackgroundAppFrame gives a freshly started frontend module its live
// frame without surfacing a tab. Frame-transport capabilities become callable
// immediately, and the launch-boundary verification is paid right after start
// instead of at the user's first click.
export async function ensureBackgroundAppFrame(name, port, observed = null) {
  await getModuleWindows()?.ready;
  // Inventory can resolve after a newer status/stop. Only the latest accepted
  // snapshot may create a frame; never revive a stopped or removed module.
  if (observed && (backgroundFrameSnapshot.get(name) !== observed || observed.status !== 'running' || !observed.frontend || versionActivations.get(name)?.pending)) return;
  if (moduleWindows?.has(name)) return;
  const existing = openApps.get(name);
  const entry = existing || createAppEntry(name, Number(port) || 0, true, false, { ifUnowned: true });
  if (entry && observed) {
    syncOpenAppFrameMetadata(observed, {reload: !!existing});
    restoreVersionActivationTab(observed);
  }
  return entry?.ready;
}

// wakeAppFrame asks an existing frame to re-authenticate and announce its
// tools again. It never replaces a frame: another shell window may hold this
// app's one live frame, and replacing on every event would make two windows
// take it from each other. Replacement waits for the host's module_frame_reload,
// which comes only when no window has a ready frame.
function wakeAppFrame(name) {
  const entry = openApps.get(name);
  if (!entry?.iframe || entry.frozenCover) return;
  // Opaque sandbox origins cannot be named as targetOrigin. The message
  // carries no data, and the SDK accepts it only from this exact parent.
  try { entry.iframe.contentWindow?.postMessage({ type: 'multidex:frame:wake', v: 1 }, '*'); } catch (_) { /* detached frame */ }
}

// syncBackgroundAppFrames repairs the background-frame registry from a status
// snapshot: every running frontend module keeps a live frame.
export function syncBackgroundAppFrames(modules) {
  backgroundFrameSnapshot.clear();
  for (const module of modules || []) if (module?.name) backgroundFrameSnapshot.set(module.name, module);
  for (const m of modules || []) {
    if (!m || m.status !== 'running' || !m.frontend || versionActivations.get(m.name)?.pending) continue;
    if (!openApps.has(m.name)) void ensureBackgroundAppFrame(m.name, m.port, m)?.catch?.(() => {});
    syncOpenAppFrameMetadata(m);
    restoreVersionActivationTab(m);
  }
}

function syncOpenAppFrameMetadata(module, { reload = true } = {}) {
  const entry = openApps.get(module?.name);
  if (!entry) return;
  syncOpenAppPresentation(module);
  let changed = false;
  if (module.package_digest != null) {
    const digest = String(module.package_digest);
    changed = !!entry.packageDigest && entry.packageDigest !== digest;
    entry.packageDigest = digest;
  }
  if (module.port != null) {
    const port = Number(module.port) || 0;
    const baseURL = port ? `/v1/${encodeURIComponent(module.name)}/` : `/modules/${encodeURIComponent(module.name)}/index.html`;
    changed ||= entry.baseURL !== baseURL;
    entry.port = port;
    entry.baseURL = baseURL;
  }
  if (module.version != null) {
    const version = String(module.version);
    changed ||= !!entry.version && entry.version !== version;
    entry.version = version;
  }
  if (reload && !entry.startupWaiting) {
    syncOpenAppProcessEpoch(module.name, module.start_time);
    if (changed) reloadAppView(module.name);
  } else if (module.start_time) entry.startTime = String(module.start_time);
}

function syncOpenAppPresentation(module) {
  const entry = openApps.get(module?.name);
  if (!entry) return;
  // Lifecycle SSE payloads may omit presentation fields. Only a full metadata
  // value can replace a label; an explicit empty name restores the ID fallback.
  if (Object.hasOwn(module, 'display_name')) {
    entry.displayName = moduleDisplayName(module);
    entry.iframe.title = entry.displayName;
    if (activeAppName === module.name) setAppNavTarget(entry.iframe, module.name, entry.displayName);
  }
}

function restoreVersionActivationTab(module) {
  const activation = versionActivations.get(module.name);
  if (!activation || activation.pending || (activation.version && activation.version !== module.version)) return;
  const entry = openApps.get(module.name);
  if (!entry) return;
  versionActivations.delete(module.name);
  activation.loading?.remove();
  const tab = activation.tab;
  if (tab) {
    entry.background = false;
    entry.lane?.skip();
    entry.returnSection = tab.returnSection;
    // A restart can retire the old document. Put the replacement tab back in
    // its original slot, without changing any other tab's relative order.
    const following = tab.order.slice(tab.order.indexOf(module.name) + 1).find(name => openApps.has(name));
    if (following) {
      const entries = [...openApps.entries()].filter(([name]) => name !== module.name);
      openApps.clear();
      for (const [name, value] of entries) {
        if (name === following) openApps.set(module.name, entry);
        openApps.set(name, value);
      }
    }
    if (tab.active && tab.selection === appTabSelectionRevision) activateAppTab(module.name, { automatic: true });
    else renderAppTabs();
  }
  if (activation.reload && entry.sourceAssigned) reloadAppView(module.name);
  getAppDocking()?.render();
  getAppTransfer()?.refresh();
}

async function openAppView(name, port, metadata = getModuleMetadata(name), options = {}) {
  await getModuleWindows()?.ready;
  options.assertCurrent?.();
  if (moduleWindows?.has(name)) {
    // A drag may finish while the agent awaits module status. Recheck at the
    // ownership-changing operation, never reclaim a child for a shell action.
    if (options.preserveWindow) throw new Error('App is open in a separate window; select its current ui.windows target');
    await moduleWindows.cancel(name);
  }
  let entry = openApps.get(name);
  if (!entry) entry = createAppEntry(name, port, false, !!metadata && effectiveState(metadata) === 'starting');
  if (!entry) return;
  if (metadata) syncOpenAppFrameMetadata({...metadata, name});
  // A deliberate open promotes a background frame: the tab appears now.
  entry.background = false;
  entry.lane?.skip();

  // Both Dashboard and Library get their visual response synchronously. Only
  // the protected document navigation remains behind the asynchronous gate.
  activateAppTab(name);
  showSection('app-view');

  await entry.ready;
  return entry;
}

export async function openInstalledApp(name, options = {}) {
  try {
    const status = await readModuleStatus();
    options.assertCurrent?.();
    // The direct launch is also a fresh host snapshot. Reconcile presentation
    // immediately so a subsequent Library click cannot reuse an older label.
    void loadApps({status});
    const modules = Array.isArray(status.modules) ? status.modules : Object.values(status.modules || {});
    let app = modules.find(module => module.name === name);
    if (!app) throw new Error(`App "${name}" not found`);
    setVerifyRunning(!!status.verify?.running, status.verify?.autostart);
    if (app.status !== 'running') {
      const pending = getPending(name);
      if (pending && pending !== 'starting') {
        throw new Error(`App "${name}" is busy (${pending})`);
      }

      const startsHere = effectiveState(app) !== 'starting';
      if (!startsHere) {
        const entry = await openAppView(name, Number(app.port) || 0, app, options);
        await waitForAppFrame(entry);
        return entry;
      }
      if (startsHere) {
        setPending(name, 'starting');
        showToast(`Starting ${moduleDisplayName(app)}...`, 'info');
      }
      let startAccepted = false;
      try {
        if (startsHere) {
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
        }
        app = await waitForModuleStatus(name, 'running', MODULE_READY_TIMEOUT_MS);
        if (startsHere) showToast(`${moduleDisplayName(app)} started`, 'success');
      } catch (error) {
        if (startsHere && startAccepted && error?.code !== 'package_dependencies_missing' && !error?.hostError && !error?.statusReadFailed) await stopModuleAfterFailedStart(name);
        throw error;
      } finally {
        if (startsHere) {
          clearPending(name);
          // Repainting the Library is secondary to this launch. A transient
          // status refresh failure must not turn a successfully started app
          // into an "Open app failed" result.
          await refreshAppsState().catch(() => {});
        }
      }
    }
    const current = currentModuleStatus(status);
    app = (Array.isArray(current.modules) ? current.modules : Object.values(current.modules || {})).find(module => module.name === name);
    if (!app || app.status !== 'running') throw new Error(`App "${name}" is no longer running`);
    const entry = await openAppView(name, Number(app.port) || 0, app, options);
    await waitForAppFrame(entry);
    return entry;
  } catch (e) {
    if (e?.name !== 'AbortError' && !reportDependencyError(e)) showToast(`Open app failed: ${formatFriendlyError(e, t)}`, 'error');
    if (options.throwOnError) throw e;
    return null;
  }
}

// A page can need minutes on a busy computer or a slow network.
const FRAME_LOAD_TIMEOUT_MS = 180_000;

async function waitForAppFrame(entry, timeoutMs = FRAME_LOAD_TIMEOUT_MS) {
  if (!entry?.iframe) return Promise.reject(new Error('App frame is unavailable'));
  const name = entry.iframe.dataset.appName;
  // A tool arriving during the debounce or the slower capability mint must
  // drain the exact per-app navigation chain. A fixed delay can otherwise
  // observe loaded=true from the document that is about to be replaced.
  while (true) {
    requireCurrentAppEntry(name, entry);
    if (entry.reloadTimer) {
      clearTimeout(entry.reloadTimer);
      entry.reloadTimer = 0;
      await reloadAppFrame(entry);
      continue;
    }
    const pending = appLaunchTails.get(name);
    if (!pending) break;
    await pending;
  }
  requireCurrentAppEntry(name, entry);
  if (entry.loaded) return entry;
  return waitForFrameLoad(entry, timeoutMs, 'Timed out waiting for the app to load');
}

function reloadAppFrame(entry, { ifUnowned = false } = {}) {
  const name = entry.iframe.dataset.appName;
  return queueAppLaunch(name, async () => {
    requireCurrentAppEntry(name, entry);
    // A selected archive can change between a web-only frontend and a backend
    // process. Read its actual route before minting the replacement capability.
    const status = await readModuleStatus();
    requireCurrentAppEntry(name, entry);
    const modules = Array.isArray(status.modules) ? status.modules : Object.values(status.modules || {});
    let module = modules.find(item => item.name === name);
    if (module?.status === 'starting') module = await waitForModuleStatus(name, 'running', MODULE_READY_TIMEOUT_MS);
    requireCurrentAppEntry(name, entry);
    if (!module || module.status !== 'running' || !module.frontend) {
      closeAppTab(name);
      throw appFrameCancelled(name);
    }
    syncOpenAppFrameMetadata(module, { reload: false });
    const nextURL = await mintAppFrameSource(entry, {
      reload: Date.now().toString(36),
      debug: entry.debug,
      ifUnowned,
    });
    requireCurrentAppEntry(name, entry);
    const loaded = waitForNextFrameLoad(entry);
    // Preserve the usable current document while a slow capability hand-off
    // is pending. Only mark it unavailable once replacement navigation starts.
    entry.documentRevision = (entry.documentRevision || 0) + 1;
    entry.loaded = false;
    const bridge = getAppDebugBridgeRevision(entry.iframe);
    entry.lastURL = publicAppFrameURL(setAppFrameSource(entry.iframe, nextURL));
    try {
      await Promise.race([loaded, new Promise(resolve => { entry.replaceLoad = resolve; })]);
    } finally { entry.replaceLoad = null; }
    if (entry.debug && entry.loaded) await waitForAppDebugBridge(entry.iframe, bridge);
    return { reloaded: true, url: entry.lastURL };
  });
}

function reloadAppForDebug(entry) {
  clearTimeout(entry.reloadTimer);
  entry.reloadTimer = 0;
  return reloadAppFrame(entry);
}

function waitForNextFrameLoad(entry, timeoutMs = FRAME_LOAD_TIMEOUT_MS) {
  return waitForFrameLoad(entry, timeoutMs, 'Timed out waiting for the app to reload');
}

function waitForFrameLoad(entry, timeoutMs, timeoutMessage) {
  if (entry.closed) return Promise.reject(appFrameCancelled(entry.iframe.dataset.appName));
  return new Promise((resolve, reject) => {
    let timer = 0;
    const cleanup = () => {
      clearTimeout(timer);
      entry.iframe.removeEventListener('load', loaded);
      entry.waitCancels.delete(cancelled);
    };
    const loaded = () => {
      cleanup();
      if (entry.debug) installAppDebugProbe(entry.iframe, entry.iframe.dataset.appName);
      resolve(entry);
    };
    const cancelled = () => {
      cleanup();
      reject(appFrameCancelled(entry.iframe.dataset.appName));
    };
    timer = setTimeout(() => {
      cleanup();
      reject(new Error(timeoutMessage));
    }, timeoutMs);
    entry.waitCancels.add(cancelled);
    entry.iframe.addEventListener('load', loaded, { once: true });
    if (entry.closed) cancelled();
  });
}

export async function runAppDebugTool(name, tool, args = {}, options = {}) {
  if (options.preserveWindow) {
    await getModuleWindows()?.ready;
    options.assertCurrent?.();
    if (moduleWindows?.has(name)) throw new Error('App is open in a separate window; select its current ui.windows target');
  }
  if (tool === 'app.open') {
    const existing = openApps.get(name);
    if (existing && isAppFrameFrozen(name, existing)) {
      throw new Error(`App "${name}" frame is frozen or owned by another window; select its active window target`);
    }
    const entry = await openInstalledApp(name, { ...options, throwOnError: true });
    if (isAppFrameFrozen(name, entry)) {
      throw new Error(`App "${name}" frame is frozen or owned by another window; select its active window target`);
    }
    if (!entry.debug) {
      entry.debug = true;
      try {
        await reloadAppForDebug(entry);
      } catch (error) {
        // A failed mint leaves the previous document usable. Let the next
        // app.open retry instrumentation instead of claiming it is active.
        if (openApps.get(name) === entry) entry.debug = false;
        throw error;
      }
    }
    // A loaded child document can still report zero geometry. Keep the shell
    // frame separate so diagnostics distinguish navigation from visibility.
    const rect = entry.iframe.getBoundingClientRect();
    return {
      opened: true, app: name, url: entry.lastURL || entry.baseURL,
      frame: {
        section: currentSection(), active: entry.iframe.classList.contains('active'),
        connected: entry.iframe.isConnected,
        width: Math.round(rect.width), height: Math.round(rect.height),
      },
    };
  }
  const entry = openApps.get(name);
  if (!entry) throw new Error(`App "${name}" is not open; call app.open first`);
  if (!entry.debug) throw new Error(`Debug instrumentation is not active for "${name}"; call app.open first`);
  assertDebugFrameCurrent(name, entry);
  activateAppTab(name);
  await waitForAppFrame(entry);
  options.assertCurrent?.();
  assertDebugFrameCurrent(name, entry);
  if (tool === 'app.reload') return reloadAppForDebug(entry);
  const sameOriginDoc = readSameOriginDocument(entry.iframe);
  const expected = {
    session: entry.frameSession,
    documentRevision: entry.documentRevision,
    bridgeRevision: getAppDebugBridgeRevision(entry.iframe),
    origin: new URL(entry.iframe.src, window.location.href).origin,
    sameOriginDoc,
  };
  let downloadPermission = '';
  const revokeDownload = id => {
    if (!id || typeof window.nativeRevokeDownloadPermission !== 'function') return;
    try { void Promise.resolve(window.nativeRevokeDownloadPermission(id)).catch(() => {}); } catch (_) { /* The host expiry still applies. */ }
  };
  if (tool === 'app.click' && typeof window.nativeArmDownloadPermission === 'function') {
    let accepting = true;
    let timer;
    try {
      const arm = Promise.resolve(window.nativeArmDownloadPermission(name, expected.origin, Date.now()));
      // A lost native reply must not stall the click. Revoke a late lease; the
      // host also bounds it from this request time, not from delayed delivery.
      arm.then(id => { if (!accepting) revokeDownload(id); }, () => {});
      downloadPermission = await Promise.race([arm, new Promise(resolve => { timer = setTimeout(() => resolve(''), 500); })]);
    } catch (_) { /* Optional native permission must not prevent the DOM click. */ }
    finally { accepting = false; clearTimeout(timer); }
  }
  try {
    assertDebugFrameCurrent(name, entry, expected);
    options.assertCurrent?.();
    const result = await executeAppDebugTool(entry.iframe, name, tool, args);
    assertDebugFrameCurrent(name, entry, expected);
    return result;
  } catch (error) {
    revokeDownload(downloadPermission);
    throw error;
  }
}

export function reloadAppView(name) {
  const activation = versionActivations.get(name);
  if (activation?.pending) { activation.reload = true; return; }
  const entry = openApps.get(name);
  if (!entry) return;
  // Startup will use the latest accepted package/route before its first mint.
  // Queuing a reload here would immediately replace that first document.
  if (entry.startupWaiting) return;
  clearTimeout(entry.reloadTimer);
  entry.reloadTimer = window.setTimeout(() => {
    entry.reloadTimer = 0;
    entry.replaceLoad?.();   // a page that is still loading is outdated now
    void reloadAppFrame(entry, { ifUnowned: Boolean(entry.background || entry.frozenCover) }).catch(error => {
      if (error?.code === 'frame_owned') { freezeAppFrame(entry); return; }
      if (error?.name !== 'AbortError' && !reportDependencyError(error)) showToast(`Reload failed: ${formatFriendlyError(error, t)}`, 'error');
    });
  }, 200);
}

function sameAppProcessEpoch(left, right) {
  if (left === right) return true;
  // Status preserves the host offset; SSE emits UTC. Compare the instant,
  // retaining Go's fractional precision so a sub-millisecond restart differs.
  const rfc3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.(\d{1,9}))?(?:Z|[+-]\d{2}:\d{2})$/;
  const a = rfc3339.exec(left);
  const b = rfc3339.exec(right);
  if (!a || !b) return false;
  const instant = Date.parse(left);
  return Number.isFinite(instant) && instant === Date.parse(right)
    && (a[1] || '').padEnd(9, '0') === (b[1] || '').padEnd(9, '0');
}

function syncOpenAppProcessEpoch(name, rawStartTime) {
  const entry = openApps.get(name);
  const startTime = String(rawStartTime || '');
  if (!entry || !startTime) return;
  const changed = !!entry.startTime && !sameAppProcessEpoch(entry.startTime, startTime);
  entry.startTime = startTime;
  if (changed) reloadAppView(name);
}

function activateAppTab(name, { automatic = false } = {}) {
  const entry = openApps.get(name);
  if (!entry) return;
  if (!automatic) appTabSelectionRevision++;
  activeAppName = name;
  for (const activation of versionActivations.values()) activation.loading?.classList.remove('active');
  getAppDocking()?.select(name);
  setAppNavTarget(entry.iframe, name, entry.displayName);
  renderAppTabs();
}

function closeAppTab(name, { fallbackSection = 'apps', userInitiated = false } = {}) {
  missingFrameRequests.delete(name);
  const entry = openApps.get(name);
  if (!entry) return;
  appDocking?.cancel();
  appTransfer?.cancel();
  if (userInitiated) {
    appTabSelectionRevision++;
    const activation = versionActivations.get(name);
    if (activation) activation.tab = null;
  }
  clearTimeout(entry.reloadTimer);
  entry.reloadTimer = 0;
  clearTimeout(entry.recoveryTimer);
  entry.recoveryTimer = 0;
  entry.closed = true;
  for (const cancel of [...entry.waitCancels]) {
    cancel();
  }
  entry.lane?.leave();
  const frameSession = entry.frameSession;
  entry.frameSession = '';
  if (frameSession) {
    // This barrier joins the same tail as a pending mint. An immediate reopen
    // therefore cannot let a late successful DELETE clear the new frame's
    // readiness after its capability has already been minted.
    void queueAppLaunch(name, () => revokeAppFrameSession(name, frameSession));
  }
  releaseAppDebugProbe(entry.iframe);
  entry.loading?.remove();
  entry.frozenCover?.remove();
  entry.iframe.remove();
  openApps.delete(name);
  const replacement = versionActivations.get(name);
  // A version switch keeps the pane, also in a split set aside behind another tab.
  const keepPane = !userInitiated && replacement?.tab && appDocking?.holds(name);
  if (keepPane) {
    replacement.loading?.remove();
    replacement.loading = createAppFrameLoadingState();
    document.getElementById('app-frames')?.appendChild(replacement.loading);
    appDocking.render();
  } else appDocking?.remove(name);
  if (activeAppName === name) {
    activeAppName = null;
    clearAppNav();
    const activation = versionActivations.get(name);
    if (activation?.tab?.active && !userInitiated) {
      // The selected app is being replaced, not deliberately closed. Keep
      // this surface in a loading state instead of surfacing a different app.
      getAppDocking()?.render();
      renderAppTabs();
      return;
    }
    // Fall back to the last app that actually has a tab; background frames
    // must never be surfaced by a neighbour's close.
    const rest = [...openApps.entries()].filter(([, e]) => !e.background).map(([n]) => n);
    if (rest.length) {
      activateAppTab(rest.includes(appDocking?.focused) ? appDocking.focused : rest[rest.length - 1], { automatic: true });
      return;
    }
    renderAppTabs();
    if (document.getElementById('section-app-view')?.classList.contains('active')) {
      window.__APP__?.showSection(fallbackSection);
    }
    return;
  }
  renderAppTabs();
}

function renderAppTabs() {
  const bar = document.getElementById('app-tabs');
  if (!bar) return;
  const docking = getAppDocking();
  if (docking?.dragging) return;
  const focused = bar.contains(document.activeElement) ? document.activeElement : null;
  const focusedApp = focused?.closest('.app-tab')?.dataset.app;
  const focusedClose = focused?.classList.contains('tab-close');
  const scrollLeft = bar.scrollLeft, previousActive = bar.dataset.activeApp;
  let activeTab = null, restoreFocus = null;
  bar.innerHTML = '';
  openApps.forEach((entry, name) => {
    // Background frames are alive but tabless until deliberately opened.
    if (entry.background) return;
    const label = entry.displayName || moduleDisplayName(name);
    const tab = document.createElement('div');
    tab.className = 'app-tab' + (name === activeAppName ? ' active' : '');
    if (docking?.names.includes(name)) tab.classList.add('app-tab--visible');
    tab.dataset.app = name;
    tab.innerHTML = `
      <button class="tab-open" type="button" aria-pressed="${name === activeAppName}">
        <span aria-hidden="true" class="tab-ico">${getModuleIcon(name, entry.version, entry.packageDigest)}</span>
        <span class="tab-label">${esc(label)}</span>
      </button>
      <button class="tab-close" type="button">
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><line x1="18" y1="6" x2="6" y2="18"/><line x1="6" y1="6" x2="18" y2="18"/></svg>
      </button>`;
    const open = tab.querySelector('.tab-open'), close = tab.querySelector('.tab-close');
    open.title = label;
    close.title = t('apps.close_tab', 'Close {name}').replace('{name}', label);
    close.setAttribute('aria-label', close.title);
    tab.addEventListener('click', () => activateAppTab(name));
    close.addEventListener('click', (e) => {
      e.stopPropagation();
      closeAppTab(name, { userInitiated: true });
    });
    docking?.bindTab(tab, name);
    if (name === activeAppName) activeTab = tab;
    if (name === focusedApp) restoreFocus = focusedClose ? close : open;
    bar.appendChild(tab);
  });
  bar.scrollLeft = scrollLeft;
  bar.dataset.activeApp = activeAppName || '';
  if (focused) (restoreFocus || activeTab?.querySelector('.tab-open'))?.focus({preventScroll: true});
  // Reveal a newly activated app only inside this strip, without scrolling
  // the whole page or losing the position on an ordinary status repaint.
  const reveal = focused && !restoreFocus ? activeTab : previousActive !== bar.dataset.activeApp ? activeTab : null;
  if (reveal && bar.clientWidth) {
    const start = reveal.offsetLeft, end = start + reveal.offsetWidth;
    if (start < bar.scrollLeft) bar.scrollLeft = start;
    else if (end > bar.scrollLeft + bar.clientWidth) bar.scrollLeft = end - bar.clientWidth;
  }
  getAppTransfer()?.refresh();
}


async function uninstallApp(name, card = null) {
  if (confirmingUninstalls.has(name) || pendingUninstalls.has(name) || getPending(name) === 'deleting') return;
  const label = moduleDisplayName(name);
  const metadata = getModuleMetadata(name);
  const fingerprint = JSON.stringify([metadata?.version || '', metadata?.package_digest || '']);
  const opener = card?.querySelector('.app-card-remove') || document.activeElement;
  let deleteData = false;
  confirmingUninstalls.add(name);
  try {
    if (!await confirmDialog({
      title: t('apps.uninstall_title', 'Uninstall module'),
      message: `${label}\n${name}${metadata?.version ? ' · ' + metadata.version : ''}\n\n${t('apps.uninstall_message', 'The module will be stopped and its installed files deleted.')}`,
      confirmLabel: t('apps.uninstall', 'Uninstall'),
      cancelLabel: t('modal.cancel', 'Cancel'), opener,
      checkbox: {
        label: tr => tr('apps.uninstall_data', 'Also delete this module’s data'),
        onChange: checked => { deleteData = checked; },
      },
    })) return;
  } finally { confirmingUninstalls.delete(name); }
  // Do not apply an old confirmation to a package replaced in the background.
  const current = getModuleMetadata(name);
  if (JSON.stringify([current?.version || '', current?.package_digest || '']) !== fingerprint) {
    showToast(t('apps.uninstall_changed', 'The module changed. Review it before uninstalling.'), 'warning');
    await refreshAppsState();
    return;
  }
  if (pendingUninstalls.has(name) || getPending(name) === 'deleting') return;
  pendingUninstalls.add(name);
  setPending(name, 'deleting');
  const removeBtn = card?.querySelector('.app-card-remove');
  const configBtn = card?.querySelector('.app-card-config');
  setDeletingState(card, true);
  setButtonBusy(removeBtn, true);
  if (configBtn) configBtn.disabled = true;
  showToast(t('apps.uninstall_pending', 'Removing {name}…').replace('{name}', label), 'info');
  try {
    const resp = await fetch(`/api/v1/modules/${encodeURIComponent(name)}${deleteData ? '?delete_data=true' : ''}`, { method: 'DELETE', headers: csrfHeaders() });
    const data = await resp.json();
    if (!resp.ok) throw new Error(data.error || `HTTP ${resp.status}`);
    showToast(t('apps.uninstall_success', '{name} uninstalled').replace('{name}', label), 'success');
    clearPending(name);
    pendingUninstalls.delete(name);
    card?.remove();
    updateEmptyState();
    await refreshAppsState();
  } catch (e) {
    showToast(t('apps.uninstall_failed', 'Uninstall failed: {error}').replace('{error}', formatFriendlyError(e, t)), 'error');
    clearPending(name);
    pendingUninstalls.delete(name);
    setDeletingState(card, false);
    setButtonBusy(removeBtn, false);
    if (configBtn) configBtn.disabled = false;
    await refreshAppsState();
  }
}

async function refreshAppsState() {
  await window.__APP__?.refreshState?.({ sharing: true });
}

function setCardBusy(card, isBusy) {
  if (!card) return;
  card.classList.toggle('app-card--busy', isBusy);
  card.querySelectorAll('button').forEach(btn => { btn.disabled = isBusy; });
}

function updateEmptyState() {
  const grid = document.getElementById('apps-list');
  const empty = document.getElementById('apps-empty');
  if (!grid || !empty) return;
  const hasCards = !!grid.querySelector('.app-card-large');
  empty.classList.toggle('hidden', hasCards);
}

function setDeletingState(card, isDeleting) {
  if (!card) return;
  card.classList.toggle('app-card--deleting', isDeleting);
  card.querySelectorAll('button').forEach(btn => { btn.disabled = isDeleting; });
}

// keepClickable reports work without taking the control away — for an action that
// may be started again while the previous one is still running. text may be a
// render function (tr => …): the busy caption then follows a language switch.
function setButtonBusy(button, isBusy, text = '', { keepClickable = false } = {}) {
  if (!button) return;
  if (isBusy) {
    if (!button.dataset.originalHtml) button.dataset.originalHtml = button.innerHTML;
    // A busy button keeps its spinner element across label changes: rebuilding
    // it restarts the rotation from zero, and every relabel — reading the
    // package, the queue taking over, the queued count ticking — read as the
    // spinner jerking back.
    let spinner = button.querySelector(':scope > .btn-spinner');
    if (!spinner) {
      button.textContent = '';
      spinner = document.createElement('span');
      spinner.className = 'btn-spinner';
      spinner.setAttribute('aria-hidden', 'true');
      button.append(spinner, '');
    }
    if (typeof text === 'function') bindText(spinner.nextSibling, text);
    else {
      unbindText(spinner.nextSibling);
      spinner.nextSibling.textContent = text || '';
    }
    button.disabled = !keepClickable;
  } else {
    const caption = button.querySelector(':scope > .btn-spinner')?.nextSibling;
    if (caption) unbindText(caption);
    button.innerHTML = button.dataset.originalHtml || button.innerHTML;
    delete button.dataset.originalHtml;
    // Restored captions keep their data-i18n keys; one whose language changed
    // while the button was busy is brought to the current language at once.
    button.querySelectorAll('[data-i18n]').forEach(node => { node.textContent = t(node.dataset.i18n, node.dataset.i18nDefault ?? node.textContent); });
    button.disabled = false;
  }
}

function closeAppView() {
  window.__APP__?.showSection('apps');
}

function closeAppViewIfStopped(name, status) {
  if (!name || status === 'running' || status === 'starting') return;
  missingFrameRequests.delete(name);
  backgroundFrameSnapshot.delete(name);
  const entry = openApps.get(name);
  if (!entry) return;
  const wasBackground = entry.background;
  closeAppTab(name);
  // A silently managed background frame disappears silently too, and a stop
  // requested from the Library reports itself.
  if (!wasBackground && !versionActivations.has(name) && getPending(name) !== 'stopping') showToast(`${moduleDisplayName(name)} stopped`, 'info');
}

function reconcileOpenAppTabs(modules) {
  const starting = new Set(modules.filter(module => module && openApps.get(module.name)?.startupWaiting && effectiveState(module) === 'starting').map(module => module.name));
  for (const name of staleOpenAppNames(openApps.keys(), modules)) {
    if (starting.has(name)) continue;
    closeAppTab(name);
  }
  for (const module of modules) {
    if (module?.frontend === false) closeAppTab(module.name);
  }
  for (const [name, activation] of versionActivations) {
    if (activation.pending) continue;
    const module = modules.find(item => item?.name === name);
    if (module?.status === 'starting') closeAppTab(name);
    if (!module || !module.frontend || !['running', 'starting'].includes(module.status)) {
      versionActivations.delete(name);
      activation.loading?.remove();
      appDocking?.remove(name);
      if (activation.tab?.active && !activeAppName && currentSection() === 'app-view') {
        const survivor = appDocking?.focused;
        if (survivor && openApps.has(survivor) && !openApps.get(survivor).background) activateAppTab(survivor, {automatic: true});
        else showSection(activation.tab.returnSection || 'apps');
      }
    }
  }
}

export function getModuleIcon(name, version, packageDigest) {
  const module = getModuleMetadata(name);
  const digest = packageDigest ?? (version == null || version === module?.version ? module?.package_digest : '');
  const stamp = digest ? `${version ?? module?.version ?? ''}:${digest}` : version ?? module?.version;
  return moduleIconMarkup(name, stamp);
}

function matchingIconRefresh(name, packageDigest) {
  if (!packageDigest) return null;
  const recent = recentIconRefreshes.get(name);
  if (!recent || recent.packageDigest !== packageDigest || Date.now() - recent.started > ICON_REFRESH_DEDUPE_MS) {
    return null;
  }
  return recent.request;
}

export function refreshModuleIcon(name, version, packageDigest = '') {
  const pending = iconRefreshFallbacks.get(name);
  if (pending) {
    clearTimeout(pending);
    iconRefreshFallbacks.delete(name);
  }
  const duplicate = matchingIconRefresh(name, packageDigest);
  if (duplicate) return duplicate;
  const request = revalidateModuleIcon(name, version, { force: true });
  if (packageDigest) {
    const record = { packageDigest, request, started: Date.now() };
    recentIconRefreshes.set(name, record);
    setTimeout(() => {
      if (recentIconRefreshes.get(name) === record) recentIconRefreshes.delete(name);
    }, ICON_REFRESH_DEDUPE_MS);
  }
  return request;
}

// The install response is reliable even while SSE is disconnected, but the
// normal module_installed event arrives first and refreshes immediately. Keep
// this short fallback instead of issuing the same no-store request twice.
export function scheduleModuleIconRefresh(name, version, packageDigest = '') {
  if (matchingIconRefresh(name, packageDigest)) return;
  const pending = iconRefreshFallbacks.get(name);
  if (pending) clearTimeout(pending);
  const timer = setTimeout(() => {
    if (iconRefreshFallbacks.get(name) !== timer) return;
    iconRefreshFallbacks.delete(name);
    void refreshModuleIcon(name, version, packageDigest);
  }, ICON_REFRESH_FALLBACK_MS);
  iconRefreshFallbacks.set(name, timer);
}
