import {api, listen, configureEventWindow} from './api.js';
import {configureAppFrame, moduleFrameSource, setAppFrameSource, retireAppFrameSession, revokeAppFrameSession} from './app-frame.js';
import {initTheme} from './theme.js';
import {initI18n} from './i18n.js';
import {initAppTransfer} from './ui/app-transfer.js';
import {initDebugUIBridge} from './debug-ui-bridge.js';
import {createModuleWindowDebug} from './ui/module-window-debug.js';
import {prepareAppDebugProbe, releaseAppDebugProbe} from './ui/app-debug.js';

const root = document.getElementById('app-frames'), state = document.getElementById('module-window-state');
const message = document.getElementById('module-window-message'), retry = document.getElementById('module-window-retry');
let name = '', nativeWindowID = '', frame = null, session = '', minted = 0, retired = false, loaded = false, busy = false, closed = false, booted = false;
let readySession = '', resolveDocument = null, blockedReason = '', latestTakeover = null;
let documentRevision = 0, disposeDebugUI = null;
const transfer = initAppTransfer({overlayRoot: root, onDocumentReady: value => {
  if (value.name === name && value.session === session) {readySession = value.session; resolveDocument?.();}
}, getFrames: () => frame && session ? [{name, iframe: frame, session, visible: loaded && !retired && state.hidden}] : []});
function show(text, canRetry = false) { state.hidden = false; message.textContent = text; retry.hidden = !canRetry; }
function freeze(text = 'Opened in another window') {
  blockedReason = text; retired = true; documentRevision++; if (frame) {frame.inert = true; releaseAppDebugProbe(frame);} transfer.cancel(); retireAppFrameSession(name, session); transfer.refresh(); show(text, true);
}
async function load() {
  if (busy || closed) return;
  busy = true; documentRevision++; loaded = false; retired = false; blockedReason = ''; readySession = ''; resolveDocument = null; transfer.cancel(); show('Loading...');
  let candidate = null;
  try {
    const status = await api('GET', '/api/v1/status');
    const modules = Array.isArray(status.modules) ? status.modules : Object.values(status.modules || {});
    const module = modules.find(item => item.name === name);
    if (!module?.frontend || module.status !== 'running') throw new Error('Module is not running');
    document.title = module.display_name || name;
    const next = candidate = configureAppFrame(document.createElement('iframe'), name); next.className = 'module-window-frame'; next.title = document.title;
    prepareAppDebugProbe(next, name);
    let nextSession = '', nextMinted = 0;
    const source = await moduleFrameSource(name, module.port ? `/v1/${encodeURIComponent(name)}/` : `/modules/${name}/index.html`, {
      frame: next, nativeWindowID, debug: true, onSession: (value, stamp) => {nextSession = value; nextMinted = stamp;}, onRetired: () => freeze(),
    });
    if (closed || !await window.nativeModuleWindowTrack(nextSession)) { await revokeAppFrameSession(name, nextSession); return; }
    if (session && session !== nextSession) await revokeAppFrameSession(name, session);
    if (frame) releaseAppDebugProbe(frame); frame?.remove(); frame = next; session = nextSession; minted = nextMinted;
    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('Module did not load')), 20000);
      let firstLoad = true;
      next.addEventListener('load', () => {
        if (!firstLoad && frame === next && !closed) {
          documentRevision++; readySession = ''; releaseAppDebugProbe(next); prepareAppDebugProbe(next, name); transfer.refresh();
        }
        firstLoad = false; clearTimeout(timer); resolve();
      });
      next.addEventListener('error', () => {clearTimeout(timer); reject(new Error('Module could not load'));}, {once:true});
      setAppFrameSource(next, source); root.append(next);
    });
    if (closed || frame !== next) return;
    loaded = true; transfer.refresh();
    if (readySession !== session) await new Promise((resolve, reject) => {
      const timer = setTimeout(() => {resolveDocument = null; reject(new Error('Module did not initialize'));}, 15000);
      resolveDocument = () => {clearTimeout(timer); resolveDocument = null; resolve();};
      if (readySession === session) resolveDocument();
    });
    if (closed || frame !== next) return;
    if (blockedReason) freeze(blockedReason);
    else if (latestTakeover && latestTakeover.session !== session && latestTakeover.minted > minted) freeze();
    else {next.inert = false; state.hidden = true;}
    transfer.refresh();
    if (!await window.nativeModuleWindowReady()) throw new Error('Window handoff was cancelled');
    booted = true;
  } catch (error) {
    if (!booted) await window.nativeModuleWindowFailed?.();
    else freeze(error.message || 'Module unavailable');
  } finally { if (candidate && candidate !== frame) releaseAppDebugProbe(candidate); busy = false; }
}
retry.addEventListener('click', () => void load());
window.addEventListener('pagehide', () => {closed = true; documentRevision++; disposeDebugUI?.(); if (frame) releaseAppDebugProbe(frame); transfer.dispose();}, {once:true});
try {
  if (typeof window.nativeModuleWindowInfo !== 'function') throw new Error('Open this module from Multidex');
  const info = await window.nativeModuleWindowInfo();
  if (!/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(info?.name || '')) throw new Error('Invalid module window');
  name = info.name; nativeWindowID = info.id;
  configureEventWindow({nativeWindowID});
  const runAppTool = createModuleWindowDebug({getFrame: () => ({app: name, iframe: frame, session,
    revision: documentRevision, closed, retired, ready: loaded && !busy && readySession === session && state.hidden})});
  disposeDebugUI = initDebugUIBridge({runAppTool, shell: false});
  initTheme(); await initI18n();
  listen('module_frame_taken', ({payload}) => {
    if (payload?.name !== name || typeof payload.session !== 'string' || !Number.isFinite(Number(payload.minted))) return;
    const next = {session:payload.session,minted:Number(payload.minted)};
    if (!latestTakeover || next.minted > latestTakeover.minted) latestTakeover = next;
    if (!busy && next.session !== session && next.minted > minted) freeze();
  });
  listen('module_status_changed', ({payload}) => {if (payload?.name === name && !['running','starting'].includes(payload.status)) freeze('Module stopped');});
  listen('module_uninstalled', ({payload}) => {if (payload?.name === name) freeze('Module removed');});
  await load();
} catch (error) {show(error.message || 'Module window unavailable'); await window.nativeModuleWindowFailed?.();}
