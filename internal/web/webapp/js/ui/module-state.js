const pendingStates = new Map();
const listeners = new Set();

// ── Unified module lifecycle state ───────────────────────────────────────────
// Every surface (engine table, apps grid) renders from effectiveState() and
// nothing else, so a module can never look different in two places.

let verifyRunningFlag = false;
let verifyAutostartFlag = true;

// setVerifyRunning records the backend's startup signature pass (verify in
// /api/v1/status, ended by the startup_verify SSE event).
export function setVerifyRunning(running, autostart) {
  verifyRunningFlag = !!running;
  // The host captures this intent when its startup pass begins. A later
  // settings edit does not change which modules that pass will launch.
  if (typeof autostart === 'boolean') verifyAutostartFlag = autostart;
}

// effectiveState resolves one module to a single lifecycle word:
// installing | deleting | stopping | starting | running | stopped | error...
// Click intents (pending) win; a real backend status is next; and while the
// startup pass runs, an autostart module that has not reached its phase-1
// turn yet is already "starting" — phase 1 WILL launch it, the UI must not
// pretend it is idle.
export function effectiveState(m) {
  const pending = getPending(m.name);
  if (pending) return pending;
  if (m.status && m.status !== 'stopped') return m.status;
  if (verifyRunningFlag && verifyAutostartFlag && m.autostart) return 'starting';
  return m.status || 'stopped';
}

export function setPending(name, state) {
  if (!name) return;
  if (pendingStates.get(name) === state) return;
  pendingStates.set(name, state);
  notify();
}

export function clearPending(name) {
  if (!name) return;
  if (pendingStates.delete(name)) notify();
}

export function getPending(name) {
  return pendingStates.get(name);
}

export function hasPending(name) {
  return pendingStates.has(name);
}

export function onPendingChange(listener) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

export function reconcilePending(modules) {
  const known = new Set((modules || []).map(m => m.name));
  let changed = false;
  for (const [name, state] of pendingStates.entries()) {
    if ((state === 'installing' || state === 'starting' || state === 'stopping') && !known.has(name)) continue;
    if (known.has(name)) continue;
    pendingStates.delete(name);
    changed = true;
  }
  if (changed) notify();
}

function notify() {
  listeners.forEach(listener => {
    try {
      listener();
    } catch (_) {}
  });
}
