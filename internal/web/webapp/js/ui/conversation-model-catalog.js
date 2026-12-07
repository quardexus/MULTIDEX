import { conversationModelDetailsURL, resolveConversationEffort } from './conversation-effort.js';

// Catalogs are presentation data, never a saved model choice. Keep the last
// successful list visible while refreshing; a changed provider invalidates
// both its metadata and any older response still in flight.
export function createConversationModelCatalog({api, now = () => Date.now(), maxAge = 60_000}) {
  const records = new Map(), latest = new Map(), pending = new Map(), names = new Map();
  let sequence = 0;
  const keyFor = conversationModelDetailsURL;
  function reusable(provider, model) {
    const exact = records.get(keyFor(provider, model));
    const last = latest.get(provider);
    // Only advertised facts for this exact model/default may answer another
    // native capability query. Legacy name-only catalogs stay reusable, but
    // resolve to unknown and never advertise provider-wide effort choices.
    const namesOnly = last && !last.value.effort && !last.value.model_details?.length;
    if (provider.startsWith('cli:') && last && (!exact || last.sequence > exact.sequence) &&
      (namesOnly || resolveConversationEffort(last.value, model).known)) return last;
    return exact || null;
  }
  function preview(record) {
    if (!record) return null;
    if (now() - record.at < maxAge) return record.value;
    // Keep names available immediately, but don't advertise expired effort
    // choices while refreshing, or after a failed capability probe.
    return record.preview ||= {...record.value, model_details: [], effort: {source: 'unknown', options: []}};
  }
  return {
    peek(provider, model = '') { return preview(reusable(provider, model) || latest.get(provider)); },
    load(provider, model = '') {
      const cached = reusable(provider, model);
      if (cached && now() - cached.at < maxAge) return Promise.resolve(cached.value);
      const key = keyFor(provider, model);
      if (!pending.has(key)) {
        const order = ++sequence;
        const request = api('GET', key).then(value => {
          if (pending.get(key)?.request === request) {
            const record = {provider, value, at: now(), sequence: order};
            records.delete(key); records.set(key, record);
            if (!latest.has(provider) || latest.get(provider).sequence < order) latest.set(provider, record);
            // Effort queries may visit many models; bound retained snapshots.
            if (records.size > 64) records.delete(records.keys().next().value);
            return reusable(provider, model)?.value || value;
          }
          return value;
        }).finally(() => { if (pending.get(key)?.request === request) pending.delete(key); });
        pending.set(key, {provider, request});
      }
      return pending.get(key).request;
    },
    // A native CLI lists model names well before its effort facts. The picker
    // shows them meanwhile; they never answer load(), which needs capabilities.
    loadNames(provider) {
      const entry = names.get(provider);
      if (entry?.value && now() - entry.at < maxAge) return Promise.resolve(entry.value);
      if (entry?.request) return entry.request;
      const next = {value: entry?.value || null, at: entry?.at || 0, request: null};
      next.request = api('GET', `/api/v1/agent/providers/${encodeURIComponent(provider)}/models`).then(value => {
        const result = {models: [...new Set((Array.isArray(value?.models) ? value.models : []).filter(model => typeof model === 'string' && model))]};
        if (names.get(provider) === next) { next.value = result; next.at = now(); }
        return result;
      }).finally(() => { if (names.get(provider) === next) next.request = null; });
      names.set(provider, next);
      return next.request;
    },
    // The names last listed for a provider, however old: they only label the
    // choices while facts load, so a repaint can show them synchronously.
    peekNames(provider) { return names.get(provider)?.value || null; },
    invalidate(provider) {
      if (provider === undefined) { records.clear(); latest.clear(); pending.clear(); names.clear(); return; }
      latest.delete(provider); names.delete(provider);
      for (const [key, record] of records) if (record.provider === provider) records.delete(key);
      for (const [key, record] of pending) if (record.provider === provider) pending.delete(key);
    },
  };
}
