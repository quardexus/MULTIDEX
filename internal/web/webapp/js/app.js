import { api, listen } from './api.js';
import { currentAppContract } from './app-contract.js';
import { adoptHostLang, configureUIPreferenceStore, initI18n, t } from './i18n.js';
import { adoptHostTheme, initTheme } from './theme.js';
import { setEl } from './util.js';
import { showSection } from './router.js';
import { initModulesSection, loadModules } from './ui/modules.js';
import { initAppsSection, loadApps, openInstalledApp, reloadAppView } from './ui/apps.js';
import { initEngineSearch, initLibrarySearch } from './ui/library-search.js';
import { initSettings, loadSettings } from './ui/settings.js';
import { initSharingSection, loadSharing } from './ui/sharing.js';
import { initPlexus, loadPlexus } from './ui/plexus.js';
import { initConfigEditor } from './ui/config-editor.js';
import { initUpdates, startUpdateWatch } from './ui/updates.js';
import { initAppNav } from './ui/app-nav.js';
import { hasPending, onPendingChange } from './ui/module-state.js';
import { currentModuleStatus, readModuleStatus } from './ui/module-status.js';
import { initAuthGate } from './ui/auth.js';
import { configureAppFrame, moduleFrameSource, revokeAppFrameSession, setAppFrameSource } from './app-frame.js';
import { initDebugUIBridge } from './debug-ui-bridge.js';
import { initBusApprovals } from './ui/bus-approvals.js';
import { initConversationPanel, openAgentPanel, editAppVersion } from './ui/conversation-panel.js';
import { initContextLog } from './ui/context-log.js';
import { installAlertToasts } from './components/alerts.js';
import { installDependencyAlerts, showDependencySnapshot } from './components/package-dependencies.js';
import { initNativeSelects } from './native-selects.js';
import { initMobileLayout } from './ui/mobile-layout.js';
import { initProfile } from './ui/profile.js';
import { initSecurity } from './ui/security.js';

installAlertToasts();
initNativeSelects();

let runtimeVersionRequest = null;
let shellRefreshTimer = null;
let shellRefreshGeneration = 0;
let shellRefreshNeedsSharing = false;

function refreshNativeTrayLabels() {
  if (typeof window.nativeSetTrayLabels !== 'function') return;
  try {
    void Promise.resolve(window.nativeSetTrayLabels(t('tray.open', 'Open'), t('tray.quit', 'Exit')))
      .catch(error => console.warn('Unable to update tray labels:', error));
  } catch (error) { console.warn('Unable to update tray labels:', error); }
}

function refreshNativeDesktopMenuLabels() {
  if (typeof window.nativeSetDesktopMenuLabels !== 'function') return;
  const labels = {quit: t('tray.quit', 'Exit'), edit: t('nativeMenu.edit', 'Edit'),
    undo: t('nativeMenu.undo', 'Undo'), redo: t('nativeMenu.redo', 'Redo'),
    cut: t('nativeMenu.cut', 'Cut'), copy: t('nativeMenu.copy', 'Copy'),
    paste: t('nativeMenu.paste', 'Paste'), selectAll: t('nativeMenu.selectAll', 'Select All'),
    settings: t('nav.settings', 'Settings') + '…', hide: t('nativeMenu.hide', 'Hide'),
    file: t('nativeMenu.file', 'File'), window: t('nativeMenu.window', 'Window'),
    close: t('nativeMenu.close', 'Close'), minimize: t('nativeMenu.minimize', 'Minimize')};
  try {
    void Promise.resolve(window.nativeSetDesktopMenuLabels(labels))
      .catch(error => console.warn('Unable to update desktop menu labels:', error));
  } catch (error) { console.warn('Unable to update desktop menu labels:', error); }
}

function loadRuntimeVersion() {
  if (!runtimeVersionRequest) {
    runtimeVersionRequest = api('GET', '/api/v1/version').catch(error => {
      runtimeVersionRequest = null;
      throw error;
    });
  }
  return runtimeVersionRequest;
}

function readInitial(request, label) {
  return request.catch(error => {
    console.error(`${label} bootstrap error:`, error);
    return null;
  });
}

function deferStartupWork(callback) {
  if (typeof window.requestIdleCallback === 'function') {
    window.requestIdleCallback(callback, { timeout: 1000 });
  } else {
    setTimeout(callback, 0);
  }
}

function mergeShellRefreshOptions({ sharing = false } = {}) {
  shellRefreshNeedsSharing ||= sharing;
}

function takeShellRefreshOptions() {
  const options = { sharing: shellRefreshNeedsSharing };
  shellRefreshNeedsSharing = false;
  return options;
}

function rescheduleSupersededOptions(options) {
  if (options.sharing) scheduleShellRefresh(options);
}

function scheduleShellRefresh(options = {}) {
  mergeShellRefreshOptions(options);
  shellRefreshGeneration += 1;
  if (shellRefreshTimer) return;
  shellRefreshTimer = setTimeout(() => {
    shellRefreshTimer = null;
    void refreshShellViews(shellRefreshGeneration, takeShellRefreshOptions());
  }, 120);
}

async function refreshShellState(options = {}) {
  mergeShellRefreshOptions(options);
  shellRefreshGeneration += 1;
  const generation = shellRefreshGeneration;
  if (shellRefreshTimer) clearTimeout(shellRefreshTimer);
  shellRefreshTimer = null;
  await refreshShellViews(generation, takeShellRefreshOptions());
}

async function refreshShellViews(generation, options) {
  const statusRequest = readInitial(readModuleStatus(), 'status refresh');
  const groupsRequest = readInitial(api('GET', '/api/v1/module-groups'), 'groups refresh');
  const [status, version] = await Promise.all([
    statusRequest,
    readInitial(loadRuntimeVersion(), 'version refresh'),
  ]);
  if (generation !== shellRefreshGeneration) {
    rescheduleSupersededOptions(options);
    return;
  }
  // Tabs and frame metadata follow status immediately. Group layout discovery
  // may finish later and must not hold a rename or reconnect repair hostage.
  await Promise.all([
    renderStatusViews(status, version),
    renderLibrary(status, groupsRequest),
  ]);
  if (generation !== shellRefreshGeneration) {
    rescheduleSupersededOptions(options);
    return;
  }
  if (!document.getElementById('section-modules')?.classList.contains('active')) return;
  const auxiliary = [];
  if (options.sharing) auxiliary.push(loadSharing());
  await Promise.all(auxiliary);
}

function trackStartupStateChanges() {
  let epoch = 0;
  const markChanged = () => { epoch += 1; };
  const stop = [
    'module_status_changed',
    'module_dependencies',
    'module_installed',
    'module_version_deleted',
    'module_uninstalled',
    'module_groups_changed',
    'startup_verify',
  ].map(event => listen(event, markChanged));
  return {
    epoch: () => epoch,
    close: () => stop.forEach(unlisten => unlisten()),
  };
}

function trackStartupConversationPresentation() {
  let latest = null;
  const deleted = new Map();
  const stop = listen('agent_session_changed', event => {
    const value = event.payload;
    if (value?.deleted && value.session_id) {
      deleted.set(value.session_id, value);
      if (latest?.presentation?.session_id === value.session_id) latest = null;
    } else if (value?.presentation?.id && !deleted.has(value.presentation.session_id)) latest = value;
  });
  return panel => {
    stop();
    for (const value of deleted.values()) panel?.controller.changed(value);
    if (latest) panel?.controller.changed(latest);
    deleted.clear();
    latest = null;
  };
}

async function renderStatusViews(status, version) {
  status = currentModuleStatus(status);
  showDependencySnapshot(status);
  if (status) {
    const views = [loadDashboard({ status, version })];
    if (document.getElementById('section-modules')?.classList.contains('active')) {
      views.push(loadModules(status));
    }
    await Promise.all(views);
    return;
  }
  const views = [loadDashboard()];
  if (document.getElementById('section-modules')?.classList.contains('active')) {
    views.push(loadModules());
  }
  await Promise.all(views);
}

async function renderLibrary(status, groups) {
  await loadApps(status ? { status, groups } : null);
}

async function reconcileStartupViews(startupChanges, version) {
  // An SSE transition while a GET is in flight makes that response ordering
  // ambiguous. Discard it and retry; never repaint an older snapshot over a
  // newer event-handler render. Continuous churn is handed back to the real
  // handlers after a small bounded number of attempts.
  for (let attempt = 0; attempt < 3; attempt += 1) {
    const before = startupChanges.epoch();
    const [status, groups] = await Promise.all([
      readInitial(readModuleStatus(), 'status reconciliation'),
      readInitial(api('GET', '/api/v1/module-groups'), 'groups reconciliation'),
    ]);
    if (startupChanges.epoch() !== before) continue;
    await Promise.all([
      renderStatusViews(status, version),
      renderLibrary(status, groups),
    ]);
    if (startupChanges.epoch() === before) return;
  }
  console.warn('Startup state kept changing; live event handlers own reconciliation');
  scheduleShellRefresh();
}

function wireNav() {
  document.querySelectorAll('.nav-item[data-section]').forEach(el => {
    el.addEventListener('click', () => navigate(el.dataset.section));
  });
}

async function bootstrap() {
  // Register the 401 handler before the first API call: remote (tunneled)
  // access answers 401 until the admin key is entered.
  initAuthGate();
  let bootstrapReady = false;
  let reconnectPending = false;
  let streamConnections = 0;
  let snapshotStartedWithoutConnection = false;
  let resolveFirstConnection;
  const firstConnection = new Promise(resolve => { resolveFirstConnection = resolve; });
  // Register the targeted-action handler before opening the EventSource. A
  // window must never appear in the live SSE registry before it can consume
  // actions addressed to that exact connection.
  initDebugUIBridge();
  // Preserve explicit live opens while localization and the panel initialize.
  // The first history snapshot only establishes a presentation baseline.
  const handoffConversationPresentation = trackStartupConversationPresentation();
  listen('connected', () => {
    streamConnections += 1;
    if (streamConnections === 1) {
      resolveFirstConnection();
      if (!snapshotStartedWithoutConnection) return;
    }
    if (bootstrapReady) scheduleShellRefresh({ sharing: true });
    else reconnectPending = true;
  });
  initBusApprovals({ api, listen });
  initTheme();
  // The host keeps the chosen theme and language; localStorage is only this
  // origin's cache and is gone after a port or WebView profile change.
  // undefined = the host's answer is not known, null = it holds no choice.
  configureUIPreferenceStore(patch => api('PUT', '/api/v1/ui/preferences', patch));
  const hostPreferences = api('GET', '/api/v1/ui/preferences').catch(() => undefined);
  void hostPreferences.then(prefs => { if (prefs) adoptHostTheme(prefs.ui_theme ?? null); });

  // EventSource is live before the localized views register their handlers.
  // Remember any transition in that gap so an older HTTP snapshot can never
  // overwrite it without one authoritative reconciliation.
  const startupChanges = trackStartupStateChanges();

  // Translation and the cheap version read run while EventSource establishes
  // its subscription. Status snapshots start after the first `connected`, so
  // no transition can fall between snapshot capture and event subscription.
  // A short fallback keeps the UI usable if SSE itself is unavailable; its
  // eventual first connection then schedules one central reconciliation.
  // A slow answer must not hold the first paint: after a short wait start from
  // the local cache, then adopt the host's choice when it arrives.
  const hostLanguage = prefs => prefs ? (prefs.ui_lang ?? null) : undefined;
  const i18nReady = Promise.race([hostPreferences, new Promise(resolve => setTimeout(resolve, 1500))])
    .then(prefs => initI18n(hostLanguage(prefs)));
  void Promise.all([hostPreferences, i18nReady]).then(([prefs]) => adoptHostLang(hostLanguage(prefs))).catch(() => {});
  const initialVersion = readInitial(loadRuntimeVersion(), 'version');
  void initialVersion.then(version => applyRuntimeVersion(version));
  const connectedBeforeSnapshot = await Promise.race([
    firstConnection.then(() => true),
    new Promise(resolve => setTimeout(() => resolve(false), 500)),
  ]);
  snapshotStartedWithoutConnection = !connectedBeforeSnapshot;
  const snapshotEpoch = startupChanges.epoch();
  const initialStatus = readInitial(readModuleStatus(), 'status');
  const initialGroups = readInitial(api('GET', '/api/v1/module-groups'), 'groups');

  // Dynamic strings render only after the selected dictionary is ready.
  await i18nReady;
  installDependencyAlerts({listen});
  refreshNativeTrayLabels();
  refreshNativeDesktopMenuLabels();

  initModulesSection();
  initEngineSearch();
  initAppsSection();
  initLibrarySearch();
  initSettings();
  initSharingSection();
  initPlexus();
  initConfigEditor();
  initUpdates();
  initAppNav();
  initContextLog();
  // Without it the page only searches for its fonts itself.
  try { new Worker(new URL('./font-lookup.js', import.meta.url)).onerror = event => event.preventDefault(); } catch (_) { /* no workers here */ }
  handoffConversationPresentation(initConversationPanel());
  wireNav();
  initSidebarToggle();
  initMobileLayout();
  initProfile();
  // Settings → Security and, once per state, the "What to restore" window.
  initSecurity();
  onPendingChange(() => scheduleShellRefresh());
  listen('module_status_changed', scheduleShellRefresh);
  listen('module_dependencies', scheduleShellRefresh);
  listen('module_installed', () => scheduleShellRefresh({ sharing: true }));
  listen('module_version_deleted', () => scheduleShellRefresh({ sharing: true }));
  listen('module_uninstalled', () => scheduleShellRefresh({ sharing: true }));
  listen('module_groups_changed', () => scheduleShellRefresh({ sharing: true }));
  listen('startup_verify', scheduleShellRefresh);

  // Dynamic views build their strings with t() at render time; refresh them
  // on a language switch so nothing stays stuck in the old language.
  document.addEventListener('mdx:lang-changed', () => {
    refreshNativeTrayLabels();
    refreshNativeDesktopMenuLabels();
    void refreshShellState({ sharing: true });
  });

  // Reaching this point proves that the real module graph, translations and
  // event wiring are alive. Do not make update health wait for informational
  // Library/status requests: a slow local store must not roll back a healthy
  // replacement executable.
  if (typeof window.nativeUpdateReady === 'function') {
    try { void Promise.resolve(window.nativeUpdateReady()).catch(error => console.warn('Unable to confirm update readiness:', error)); }
    catch (error) { console.warn('Unable to confirm update readiness:', error); }
  }

  let status;
  let version;
  try {
    [status, version] = await Promise.all([initialStatus, initialVersion]);
    if (startupChanges.epoch() === snapshotEpoch) {
      await Promise.all([
        renderStatusViews(status, version),
        renderLibrary(status, initialGroups),
      ]);
    }

    if (startupChanges.epoch() !== snapshotEpoch) {
      await reconcileStartupViews(startupChanges, version);
    }
  } finally {
    startupChanges.close();
    bootstrapReady = true;
    if (reconnectPending) scheduleShellRefresh({ sharing: true });
  }

  // Bus registry and external update checks are informative background work.
  // They must not compete with the first useful Dashboard/Library render.
  deferStartupWork(() => {
    initBackgroundAppFrames();
    if (version) {
      startUpdateWatch(version.version, version.update_product, version.platform, version.update_package);
    }
    import('./ui/menu-snow.js').then(({ initMenuSnow }) => initMenuSnow()).catch(() => {});
  });

}

function initBackgroundAppFrames() {
  const container = document.getElementById('mdx-background-frames');
  if (!container) return;
  const frameSessions = new WeakMap();
  const ensureFrame = async (name, onDemand = false) => {
    if (!/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(name) ||
        container.querySelector(`iframe[data-app="${CSS.escape(name)}"]`)) return;
    const frame = configureAppFrame(document.createElement('iframe'), name);
    frame.dataset.app = name;
    if (onDemand) frame.dataset.onDemand = '1';
    frame.tabIndex = -1;
    frame.setAttribute('aria-hidden', 'true');
    container.appendChild(frame);
    try {
      const source = await moduleFrameSource(name, `/modules/${encodeURIComponent(name)}/index.html`, {
        frame,
        onSession: session => { frameSessions.set(frame, session); },
      });
      setAppFrameSource(frame, source);
    } catch (_) {
      void revokeAppFrameSession(name, frameSessions.get(frame));
      frame.remove();
    }
    return frame;
  };
  const refresh = async () => {
    try {
      const registry = await api('GET', '/api/v1/bus/registry');
      const background = new Set((registry.apps || [])
        .filter(app => {
          const contract = currentAppContract(app.api);
          return contract?.transport === 'frame' && contract.background;
        })
        .map(app => app.app));
      background.forEach(name => { void ensureFrame(name); });
      container.querySelectorAll('iframe[data-app]').forEach(frame => {
        if (!background.has(frame.dataset.app) && frame.dataset.onDemand !== '1') {
          void revokeAppFrameSession(frame.dataset.app, frameSessions.get(frame));
          frame.remove();
        }
      });
    } catch (_) {}
  };
  listen('bus_frame_start_required', ({payload}) => {
    if (!payload?.app) return;
    void ensureFrame(payload.app, true).then(frame => {
      if (frame) frame.dataset.onDemand = '1';
    });
  });
  listen('bus_registry_changed', refresh);
  void refresh();
}

function initSidebarToggle() {
  const sidebar = document.getElementById('sidebar');
  const btn     = document.getElementById('sidebar-toggle');
  if (!sidebar || !btn) return;

  const collapsed = localStorage.getItem('sidebar-collapsed') === '1';
  if (collapsed) {
    sidebar.classList.add('collapsed');
    sidebar.classList.add('side-compact');
  }

  let compactTimer = null;
  btn.addEventListener('click', () => {
    const isCollapsing = !sidebar.classList.contains('collapsed');
    if (compactTimer) { clearTimeout(compactTimer); compactTimer = null; }

    if (isCollapsing) {

      sidebar.classList.add('collapsed');

      compactTimer = setTimeout(() => {
        compactTimer = null;
        if (sidebar.classList.contains('collapsed')) {
          sidebar.classList.add('side-compact');
          localStorage.setItem('sidebar-collapsed', '1');
        }
      }, 50);
    } else {

      sidebar.classList.remove('side-compact');

      sidebar.classList.remove('collapsed');
      localStorage.setItem('sidebar-collapsed', '0');
    }
  });
}

async function loadDashboard(snapshot = null) {
  try {
    const [receivedStatus, version] = await Promise.all([
      snapshot?.status ? Promise.resolve(snapshot.status) : readModuleStatus(),
      snapshot?.version ? Promise.resolve(snapshot.version) : loadRuntimeVersion(),
    ]);
    applyRuntimeVersion(version);
    const status = currentModuleStatus(receivedStatus);

    const dexus = status.dexus || {};
    const mods = Array.isArray(status.modules) ? status.modules : Object.values(status.modules || {});
    const running = mods.filter(m => m.status === 'running' && !hasPending(m.name)).length;

    setEl('homeEnginePort', dexus.port || '—');
    setEl('homeRunningCount', running);
    setEl('homeTotalCount', mods.length);
    setEl('aboutDexusVersion', dexus.version || '—');
    setEl('aboutEnginePort', dexus.port || '—');
  } catch (e) {
    console.error('Dashboard load error:', e);
  }
}

function navigate(section) {
  showSection(section);
  if (section === 'home') loadDashboard();
  if (section === 'apps') loadApps();
  if (section === 'modules') Promise.all([loadModules(), loadSharing()]);
  if (section === 'plexus') loadPlexus();
  if (section === 'settings') loadSettings();
}

window.__APP__ = { navigate, showSection, refreshState: refreshShellState, openApp: openInstalledApp, reloadApp: reloadAppView, openAgentPanel, editAppVersion };


function revealVersionText() {
  document.querySelectorAll('.version-pending').forEach(el => {
    el.classList.add('version-ready');
  });
}

function applyRuntimeVersion(version) {
  const value = version?.version ? String(version.version) : '';
  if (!value) return;
  setEl('aboutVersion', value);
  setEl('sidebarVersion', value);
  revealVersionText();
}

if (document.readyState === 'loading') {
  document.addEventListener('DOMContentLoaded', bootstrap);
} else {
  bootstrap();
}
