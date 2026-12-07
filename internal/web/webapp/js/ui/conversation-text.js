// Full transcript text uses the projected turn API, not raw completion output:
// the latter can contain tool envelopes intentionally hidden from the chat.
import { createContextLogReader } from './context-log-data.js';
const pageSize = 16384;
const integer = value => Number.isSafeInteger(value) && value >= 0;
const changed = () => Object.assign(new Error('Conversation text changed while reading.'), {code:'text_changed'});
const invalid = () => Object.assign(new Error('Invalid conversation text window.'), {code:'text_window_invalid'});
const maximum = entry => entry.field === 'text' || entry.field.endsWith(':text') ? 1 << 20 : 16 << 20;

export function createConversationText({api, visible, changed: repaint, onError = () => {}}) {
  const entries = new Map(), queue = [];
  const archive = createContextLogReader(api);
  let running = 0, serial = 0, timer = null, disposed = false;
  const current = entry => !disposed && entries.get(entry.target) === entry && entry.current();
  const route = entry => `/api/v1/agent/sessions/${encodeURIComponent(entry.session)}`;
  function wake() {
    clearTimeout(timer); timer = null;
    if (disposed || !visible()) return;
    let next = Infinity;
    for (const entry of entries.values()) {
      if (!current(entry)) { entries.delete(entry.target); continue; }
      if (entry.loading || !entry.truncated || entry.loadedRevision >= entry.revision) continue;
      if (entry.retryAt > Date.now()) { next = Math.min(next, entry.retryAt); continue; }
      entry.loading = true; queue.push(entry);
    }
    if (next < Infinity) timer = setTimeout(wake, Math.max(1, next - Date.now()));
    pump();
  }
  function pump() {
    while (!disposed && visible() && running < 2 && queue.length) {
      const entry = queue.shift();
      if (!current(entry)) { entry.loading = false; continue; }
      running++;
      Promise.resolve().then(() => read(entry)).catch(error => {
        if (current(entry)) {
          entry.failures++;
          if (!entry.reported && (error.code === 'text_window_invalid' || error.code !== 'text_changed' && entry.failures >= 3)) {
            entry.reported = true; onError(error);
          }
          entry.retryAt = Date.now() + Math.min(15000, 1000 * 2 ** Math.min(entry.failures - 1, 4));
        }
      }).finally(() => { entry.loading = false; running--; wake(); });
    }
  }
  async function page(entry, offset) {
    if (!current(entry) || !visible()) return null;
    const part = await api('GET', `${route(entry)}/turns/${encodeURIComponent(entry.turnID)}/text?field=${encodeURIComponent(entry.field)}&offset=${offset}&limit=${pageSize}`);
    if (!current(entry)) return null;
    const count = typeof part?.text === 'string' ? [...part.text].length : -1;
    if (part?.offset !== offset || !integer(part.total) || part.total > maximum(entry) || !integer(part.next_offset) ||
        part.next_offset !== offset + count || part.next_offset > part.total || count > pageSize ||
        count < 0 || count === 0 && offset < part.total) throw invalid();
    return part;
  }
  async function snapshot(entry) {
    if (!current(entry) || !visible()) return null;
    const before = Number.isSafeInteger(entry.number) && entry.number > 0 ? `&before=${entry.number + 1}` : '';
    const state = await api('GET', `${route(entry)}?limit=1${before}`);
    if (!current(entry)) return null;
    const turn = [...(state?.turns || []), ...(state?.active ? [state.active] : [])].find(turn => turn.id === entry.turnID);
    if (state?.id !== entry.session || !turn || !integer(turn.revision) ||
        (turn.request_id || '') !== entry.requestID || (turn.completion_id || '') !== entry.completionID) throw changed();
    return turn;
  }
  function publish(entry, value, complete, revision) {
    if (!current(entry)) return;
    if (new TextEncoder().encode(value).length > maximum(entry)) throw invalid();
    entry.value = value; entry.complete = complete; entry.loadedRevision = revision;
    entry.failures = 0; entry.retryAt = 0;
    repaint(entry.target);
  }
  async function streamingDraft(entry, before, first) {
    // The archive is an immutable validator only. Every displayed character
    // still comes from ReadText's native projection (including tool filtering).
    const prefix = await archive.readPrefix(entry.session, entry.completionID, () => current(entry));
    if (!prefix) return;
    if (!integer(prefix.fields.draft) || prefix.unknown_tail) throw changed();
    const total = Math.min(first.total, prefix.fields.draft);
    if (!total || total < [...entry.preview].length) throw changed();
    let value = '', offset = 0, part = first;
    while (offset < total) {
      if (!part || part.total < total) throw changed();
      const projected = [...part.text].slice(0, total - offset).join('');
      let checked = '';
      while ([...checked].length < [...projected].length) {
        const raw = await archive.readWindow(entry.session, entry.completionID, prefix, 'draft', offset + [...checked].length, () => current(entry));
        if (!raw) return;
        checked += [...raw.text].slice(0, [...projected].length - [...checked].length).join('');
      }
      if (checked !== projected) throw changed();
      value += projected; offset += [...projected].length;
      if (offset < total) part = await page(entry, offset);
    }
    // Projection can shrink when a tool-envelope marker becomes identifiable.
    // Check its current extent rather than treating raw growth as visible text.
    const extent = await page(entry, total);
    const after = await snapshot(entry);
    if (!extent || !after) return;
    if (extent.total < total) throw changed();
    if (!after.draft_truncated) {
      publish(entry, after.draft || '', true, after.revision);
      return;
    }
    // A flush may briefly trail an already displayed verified prefix.
    if (entry.value.startsWith(value) && extent.total >= [...entry.value].length) value = entry.value;
    publish(entry, value, extent.total === [...value].length, before.revision);
  }
  async function read(entry) {
    if (entry.immutable) {
      let offset = [...entry.value].length;
      while (current(entry) && visible()) {
        const part = await page(entry, offset);
        if (!part) return;
        const done = part.next_offset === part.total;
        publish(entry, entry.value + part.text, done, done ? entry.revision : -1);
        offset = part.next_offset;
        if (done) return;
      }
      return;
    }
    // Turn pages have rune offsets but no version token. Fence all mutable
    // pages with the exact turn revision. Never concatenate different versions
    // or replace a previously visible full answer with its short preview.
    const before = await snapshot(entry);
    if (!before) return;
    const first = await page(entry, 0);
    if (!first) return;
    if (first.next_offset === first.total) {
      // One ReadText page is atomic under the native conversation lock. A
      // later revision does not make this intact observed value a mixed page.
      const after = await snapshot(entry);
      if (after && !after[entry.field + '_truncated']) publish(entry, after[entry.field] || '', true, after.revision);
      else if (after && entry.truncated) publish(entry, first.text, true, before.revision);
      return;
    }
    if (entry.field === 'draft' && before.state === 'running' && entry.completionID && !entry.noArchive) {
      try { await streamingDraft(entry, before, first); return; }
      catch (error) { if (error.status !== 404) throw error; entry.noArchive = true; }
    }
    let value = first.text, offset = first.next_offset, total = first.total;
    do {
      const part = await page(entry, offset);
      if (!part) return;
      if (total !== part.total) throw changed();
      total = part.total; offset = part.next_offset; value += part.text;
    } while (offset < total);
    const after = await snapshot(entry);
    if (!after) return;
    if (before.revision !== after.revision || after.revision < entry.revision) throw changed();
    publish(entry, value, true, after.revision);
  }
  return {
    update(target, options) {
      let entry = entries.get(target);
      const {preview, truncated, immutable, revision} = options;
      if (!entry || entry.identity !== options.identity || immutable && entry.preview !== preview) {
        entry = {...options, target, key: `full-text-${++serial}`, value: preview, complete: !truncated,
          loadedRevision: truncated ? -1 : revision, loading: false, failures: 0, retryAt: 0};
        entries.set(target, entry);
      } else {
        entry.current = options.current; entry.number = options.number;
        entry.revision = Math.max(entry.revision, revision);
        // Complete snapshots are authoritative, including shorter/replaced
        // output. A changed prefix also invalidates stale previously read text.
        if (revision >= entry.loadedRevision && (!truncated || !entry.value.startsWith(preview))) {
          entry.value = preview; entry.complete = !truncated;
          entry.loadedRevision = truncated ? -1 : revision;
        }
        entry.preview = preview; entry.truncated = truncated;
        if (truncated && entry.loadedRevision < entry.revision) entry.complete = false;
      }
      queueMicrotask(wake);
      return entry;
    },
    forget(root) { for (const [target] of entries) if (target === root || root.contains(target)) entries.delete(target); },
    reset() { entries.clear(); queue.length = 0; clearTimeout(timer); timer = null; },
    wake,
    dispose() { disposed = true; this.reset(); },
  };
}
