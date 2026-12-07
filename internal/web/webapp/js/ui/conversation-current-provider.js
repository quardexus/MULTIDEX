// Publish only the visible picker choice, never a chat or its native session.
// Whole-route writes are serialized; discovery/selection changes are coalesced.
export function createCurrentProviderPublisher({api, onError = () => {}}) {
  const path = '/api/v1/agent/current-route';
  const normalize = value => ({provider: String(value?.provider || ''), model: String(value?.model || ''), effort: String(value?.effort || '')});
  const same = (a, b) => a && b && a.provider === b.provider && a.model === b.model && a.effort === b.effort;
  let desired = null, saved = null, revision = null, sequence = 0, settled = 0, blocked = 0, busy = false, disposed = false, reading = null;
  function observe(value) {
    if (!Number.isSafeInteger(value?.revision) || value.revision < 0) throw new Error('Invalid current provider preference');
    revision = value.revision; saved = normalize(value);
  }
  // Startup restores this host-owned preference before a new origin may
  // publish its local/catalog fallback. Explicit writes share the same read.
  async function load() {
    if (revision !== null) return {...saved, revision};
    if (!reading) {
      const request = api('GET', path).then(value => { observe(value); return {...saved, revision}; });
      reading = request;
      request.then(() => { if (reading === request) reading = null; }, () => { if (reading === request) reading = null; });
    }
    return reading;
  }
  async function publish() {
    if (disposed || busy || !desired || sequence === settled || sequence === blocked) return;
    busy = true;
    let attempt = sequence, route = desired;
    try {
      if (revision === null) await load();
      if (disposed) return;
      // A late initial GET must publish the newest selection, not its caller's.
      attempt = sequence; route = {...desired};
      if (!same(saved, route)) observe(await api('PUT', path, {...route, expected_revision: revision}));
      settled = attempt;
    } catch (error) {
      // A lost response may have committed. Read back without replaying a
      // possibly obsolete write over a selection made by another window.
      let recovered = false;
      if (!disposed && revision !== null) {
        try { observe(await api('GET', path)); recovered = same(saved, route); } catch (_) { revision = null; }
      }
      if (recovered) settled = attempt;
      else { blocked = attempt; if (!disposed) onError(error?.message || String(error)); }
    } finally {
      busy = false;
      if (!disposed && sequence !== settled && sequence !== blocked) void publish();
    }
  }
  return {
    load,
    changed(value, {user = false} = {}) {
      if (disposed) return;
      const route = normalize(value);
      if (!route.provider || same(desired, route) && !(user && sequence === blocked)) return;
      desired = route; sequence++; void publish();
    },
    dispose() { disposed = true; },
  };
}
