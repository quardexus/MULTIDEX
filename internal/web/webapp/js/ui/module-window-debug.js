// The detached host already owns its one document. Agent operations must
// never run the main shell's app.open path or mint a replacement capability.
import {executeAppDebugTool} from './app-debug.js';

const tools = new Set(['app.inspect', 'app.click', 'app.type', 'app.key', 'app.scroll', 'app.wait']);
export function createModuleWindowDebug({getFrame, execute = executeAppDebugTool, host = globalThis.window || globalThis}) {
  const captureTarget = () => { const value = getFrame(); return value ? {...value} : null; };
  const run = async (app, tool, args = {}, context = {}) => {
    const {assertCurrent = () => {}} = context;
    assertCurrent();
    const target = context.target === undefined ? (context.target = captureTarget()) : context.target;
    if (!target || app !== target.app) throw new Error('This window belongs to a different application');
    const requireTarget = () => {
      assertCurrent();
      const current = getFrame();
      if (!target.ready || target.closed || target.retired || !current || current.closed || !current.ready || current.retired ||
          current.app !== app || current.iframe !== target.iframe || current.session !== target.session ||
          current.revision !== target.revision || !target.iframe?.isConnected || target.iframe.inert) {
        throw new Error('Module window document is unavailable or has changed');
      }
    };
    requireTarget();
    if (tool === 'app.open') {
      const rect = target.iframe.getBoundingClientRect();
      return {opened: true, app, frame: {section: 'module-window', active: true, connected: true,
        width: Math.round(rect.width), height: Math.round(rect.height)}};
    }
    if (!tools.has(tool)) throw new Error('Unsupported module-window UI tool');
    const result = await executeWithDownloadLease(host, target.iframe, app, tool, args, execute, requireTarget);
    requireTarget();
    return result;
  };
  run.captureTarget = captureTarget;
  return run;
}

// Keep native download clicks equivalent to a tab: one bounded lease on this
// exact WebView/app origin. A late lease is revoked; the click is never replayed.
async function executeWithDownloadLease(host, frame, app, tool, args, execute, requireCurrent) {
  let permission = '', origin = '';
  const revoke = id => {
    if (!id || typeof host.nativeRevokeDownloadPermission !== 'function') return;
    try { void Promise.resolve(host.nativeRevokeDownloadPermission(id)).catch(() => {}); } catch (_) {}
  };
  if (tool === 'app.click' && typeof host.nativeArmDownloadPermission === 'function') {
    let accepting = true, timer;
    try {
      origin = new URL(frame.src).origin;
      const arm = Promise.resolve(host.nativeArmDownloadPermission(app, origin, Date.now()));
      arm.then(id => {if (!accepting) revoke(id);}, () => {});
      permission = await Promise.race([arm, new Promise(resolve => {timer = setTimeout(() => resolve(''), 500);})]);
    } catch (_) { /* Native download permission is optional for ordinary clicks. */ }
    finally {accepting = false; clearTimeout(timer);}
  }
  try {
    requireCurrent();
    if (permission && new URL(frame.src).origin !== origin) throw new Error('App frame changed during the native click hand-off');
    return await execute(frame, app, tool, args);
  } catch (error) {revoke(permission); throw error;}
}
