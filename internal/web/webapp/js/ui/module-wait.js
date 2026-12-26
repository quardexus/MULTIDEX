// Shared module-lifecycle polling used by the apps grid and the modules
// table. Uses shared /api/v1/status polling, with the same 500 ms ready /
// 400 ms stopped / 300 ms appearance cadence, same 1500 ms exited-early grace.
import { api } from '../api.js';
import { readModuleStatus } from './module-status.js';

const sleep = (ms) => new Promise(resolve => setTimeout(resolve, ms));

// Starting a module may wait for its alias lock (for example behind the
// startup signature pass) and verify a large signed package before the process
// launches. Keep every UI start surface on the same generous bounded timeout.
export const MODULE_START_TIMEOUT_MS = 180_000;
export const MODULE_READY_TIMEOUT_MS = 180_000;

export function requestModuleStart(name) {
  return api('POST', `/api/v1/modules/${encodeURIComponent(name)}/start`, null, MODULE_START_TIMEOUT_MS);
}

// Docker confirms daemon-side stop/removal before replying. Keep every UI
// surface on the same bounded request; a failed request is never replayed.
export function requestModuleStop(name) {
  return api('POST', `/api/v1/modules/${encodeURIComponent(name)}/stop`, null, 120_000);
}

async function moduleFromStatus(name) {
  const data = await readModuleStatus();
  const mods = Array.isArray(data.modules) ? data.modules : Object.values(data.modules || {});
  return mods.find(m => m.name === name);
}

// isModuleAPIReady probes a running module's proxied API surface.
export async function isModuleAPIReady(name, { signal, timeoutMs = 10_000 } = {}) {
  const controller = new AbortController();
  const onAbort = () => controller.abort(signal?.reason);
  if (signal) {
    if (signal.aborted) return false;
    signal.addEventListener('abort', onAbort, { once: true });
  }
  const timer = setTimeout(() => controller.abort(), Math.max(250, timeoutMs));
  try {
    const base = `/v1/${encodeURIComponent(name)}/`;
    for (const route of ['api/version', 'health', 'api/health']) {
      const response = await fetch(`${base}${route}`, { method: 'GET', cache: 'no-store', signal: controller.signal });
      // Only the status is needed; release even an unread streaming response.
      try { await response.body?.cancel(); } catch (_) { /* status remains valid */ }
      if (response.ok) return true;
    }
    return false;
  } catch (_) {
    return false;
  } finally {
    clearTimeout(timer);
    if (signal) signal.removeEventListener('abort', onAbort);
  }
}

// waitForModuleInStatus resolves true once the module first appears in the
// status list (or false on timeout).
export async function waitForModuleInStatus(name, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      if (await moduleFromStatus(name)) return true;
    } catch (_) {
      /* transient status read error; retry until deadline */
    }
    await sleep(300);
  }
  return false;
}

// waitForModuleStatus waits until the module reaches expectedStatus and (when
// running with a port) its API answers; throws on error/early-exit/timeout.
export async function waitForModuleStatus(name, expectedStatus, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  let seenModule = false;
  let missingSince = 0;
  let lastStatusError = null;
  while (Date.now() < deadline) {
    let mod;
    try {
      mod = await moduleFromStatus(name);
      lastStatusError = null;
    } catch (error) {
      lastStatusError = error;
      await sleep(500);
      continue;
    }
    if (!mod) {
      if (seenModule) {
        if (!missingSince) missingSince = Date.now();
        if (Date.now() - missingSince > 1500) throw new Error(`${name} exited before it became ready`);
      }
      await sleep(500);
      continue;
    }
    seenModule = true;
    missingSince = 0;
    if (mod.status === 'error') {
      const err = new Error(mod.last_error || mod.lastError || `${name} failed to start`);
      err.hostError = true;
      throw err;
    }
    if (mod?.status === expectedStatus) {
      if (expectedStatus !== 'running' || !mod.port) return mod;
      const remaining = Math.max(1000, Math.min(10_000, deadline - Date.now()));
      if (await isModuleAPIReady(name, { timeoutMs: remaining })) return mod;
    }
    await sleep(500);
  }
  if (lastStatusError) {
    const err = new Error(lastStatusError.message || `${name} status check failed`);
    err.statusReadFailed = true;
    throw err;
  }
  throw new Error(`${name} did not become ready`);
}

// waitForModuleStopped resolves once the module is no longer running.
export async function waitForModuleStopped(name, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const mod = await moduleFromStatus(name);
    if (!mod || mod.status !== 'running') return mod;
    await sleep(400);
  }
  return null;
}

// stopModuleAfterFailedStart best-effort stops a module that failed to come
// up cleanly, swallowing errors.
export async function stopModuleAfterFailedStart(name) {
  try {
    await requestModuleStop(name);
    await waitForModuleStopped(name, 10000);
  } catch (_) {
    /* best effort */
  }
}
